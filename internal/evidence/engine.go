// Package evidence 实现原始证据归档（T1.1）：gzip segment + 连续游标。
//
// 关键不变量：
//   - 原始字节先落盘（临时文件 → fsync → 原子 rename），再写账；
//     归档失败不动游标，DB 失败保留归档并落独立 spool segment。
//   - 证据身份是 event_uid 与 (source_id, generation, seq)，不是摘要；
//     同摘要不同 uid 可以共存，不复用旧 AppendObservation 的内容去重。
//   - Bundle 只从 evidence_sources.cursor_seq 取连续窗口，绝不拿
//     distill_runs.window_key / finished_at 当水位。
package evidence

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/v2camp/v2mem/internal/store"
)

// ParserVersion 是当前归档记录格式版本。格式变更必须递增，旧字节仍可解。
const ParserVersion = "evidence/v1"

// 默认窗口参数：50 条 / 1MiB（见 NextEvidenceBundle）。
//
// 字节上限按「归档段大小」计，不是提示词成本：进模型的正文由
// ProposalPayloadRunes(400) × DefaultBundleLimit(50) 约束，最坏 20k rune，
// 与 maxBytes 无关。所以 byte cap 的真实作用是「一窗代表多少原始语料」，
// 调大只增加单窗覆盖的证据条数，不增加单次调用成本。
//
// 64KB 在 hook 源（p50 2.2KB）上约 20–27 条，但在 transcript 回写源
// （均值 97KB、最大 426KB）上每窗只有 1 条：2026-11-28 清积压时 6478 个序号
// 需要 ~6k 个窗，全部是 1 条窗。1MiB 让 transcript 源约 10 条/窗，
// hook 源顶到 50 条上限。
//
// 代价是重试粒度变粗：一个失败窗覆盖的证据更多，且「连续水位不越过失败窗」
// 会让这段证据一起等重试。取 1MiB 是这两者的折中，先按此观察，再决定是否上调。
const (
	DefaultBundleLimit = 50
	DefaultBundleBytes = 1 << 20
)

// Engine 同时实现 Writer 与 Reader。
type Engine struct {
	st          *store.Store
	archiveDir  string
	spoolRoot   string
	contentRoot string
}

var (
	_ Writer = (*Engine)(nil)
	_ Reader = (*Engine)(nil)
)

// Open 打开（必要时创建）证据库，并挂上同目录下的归档/ spool 路径。
func Open(dbPath string) (*Engine, error) {
	st, err := store.Open(dbPath)
	if err != nil {
		return nil, err
	}
	return New(st), nil
}

// New 复用已打开的 Store。归档与 spool 都放在库文件所在目录下：
//
//	<db-dir>/evidence/archives/<archive_hash>.jsonl.gz
//	<db-dir>/spool/<session>/seg-*.jsonl
func New(st *store.Store) *Engine {
	dir := filepath.Dir(st.Path())
	return &Engine{
		st:          st,
		archiveDir:  filepath.Join(dir, "evidence", "archives"),
		spoolRoot:   filepath.Join(dir, "spool"),
		contentRoot: store.SummaryContentRoot(st.Path()),
	}
}

func (e *Engine) Close() error { return e.st.Close() }

// ArchiveDir 暴露归档目录（诊断与测试用）。
func (e *Engine) ArchiveDir() string { return e.archiveDir }

// SpoolRoot 暴露 spool 根目录（诊断与测试用）。
func (e *Engine) SpoolRoot() string { return e.spoolRoot }

// ContentRoot 暴露外置内容目录（诊断与测试用）。
func (e *Engine) ContentRoot() string { return e.contentRoot }

// Capture 归档一条原始事件。
//
// 顺序固定：解析身份 → 写 gzip segment（临时文件→fsync→rename）→ 单事务写账。
// DB 失败时保留 segment 并把事件写进独立 spool segment；archive 失败时直接返回错误，
// 既不写账也不推进水位。
// normalizeEvent 规整一条待归档事件，单条与批量路径共用。
// Fidelity 兜底只进 meta_json，不进归档 segment，字节级幂等不受影响。
func normalizeEvent(ev RawEvent) (RawEvent, error) {
	ev.EventUID = strings.TrimSpace(ev.EventUID)
	ev.SourceID = strings.TrimSpace(ev.SourceID)
	if ev.EventUID == "" {
		return RawEvent{}, errors.New("event_uid 不能为空")
	}
	if ev.SourceID == "" {
		return RawEvent{}, errors.New("source_id 不能为空")
	}
	if ev.EventType == "" {
		ev.EventType = "raw"
	}
	if ev.ParserVersion == "" {
		ev.ParserVersion = ParserVersion
	}
	if ev.OccurredAtNS == 0 {
		ev.OccurredAtNS = time.Now().UnixNano()
	}
	if ev.Fidelity == "" {
		ev.Fidelity = resolveFidelity(ev.Raw)
	}
	return ev, nil
}

func (e *Engine) Capture(ev RawEvent) (Ref, error) {
	return e.capture(ev, true)
}

// CaptureBatch 把一批同源事件写成一个归档 segment 与一个 DB 事务。
//
// 顺序：先规整并按 event_uid 过滤已存在事件 → 读一次证据源水位预分配连续 seq
// → 一次 writeArchiveBatch（一次 fsync）→ 一次 CaptureEvidenceBatch（单事务）。
// DB 失败时保留整份归档并把整批写进一个多行 spool segment，由 DrainSpool 逐行
// 幂等回放。批内若混入不同 source_id 直接报错，避免把不同水位混进同一批。
//
// 自 2026-11-27 起是 hook transcript 补写的默认路径；单条 Capture 仍保留，
// 用于 spool 回放与显式单条写入。显式 MEM_EVIDENCE_BATCH=0 可回滚到逐条。
func (e *Engine) CaptureBatch(evs []RawEvent) ([]Ref, error) {
	if len(evs) == 0 {
		return nil, nil
	}
	refs := make([]Ref, 0, len(evs))
	pending := make([]RawEvent, 0, len(evs))
	// 批内重复 event_uid 只保留首条：否则同事务内第二条会命中判重但不推进水位，
	// 让 archive 账的 to_seq / raw_count 与实际写入行数不符。
	seenUID := make(map[string]struct{}, len(evs))
	for _, ev := range evs {
		ev, err := normalizeEvent(ev)
		if err != nil {
			return nil, err
		}
		if _, dup := seenUID[ev.EventUID]; dup {
			continue
		}
		seenUID[ev.EventUID] = struct{}{}
		rec, ok, err := e.st.LookupEvidence(ev.EventUID, ev.SourceID, ev.Generation, ev.Seq)
		if err != nil {
			return nil, fmt.Errorf("查证据身份失败: %w", err)
		}
		if ok {
			refs = append(refs, toRef(rec))
			continue
		}
		pending = append(pending, ev)
	}
	if len(pending) == 0 {
		return refs, nil
	}
	sourceID := pending[0].SourceID
	for _, ev := range pending[1:] {
		if ev.SourceID != sourceID {
			return nil, errors.New("批量归档要求批内证据源一致")
		}
	}
	head, _, err := e.st.EvidenceSourceHead(sourceID)
	if err != nil {
		return nil, fmt.Errorf("读证据源水位失败: %w", err)
	}
	for i := range pending {
		pending[i].Generation = head.Generation
		pending[i].Seq = head.LastSeq + 1 + i
	}

	seg, err := e.writeArchiveBatch(pending)
	if err != nil {
		return nil, fmt.Errorf("归档原始证据失败: %w", err)
	}

	ins := make([]store.EvidenceCaptureInput, 0, len(pending))
	var concat strings.Builder
	for i, ev := range pending {
		rawHash := sha256Hex(ev.Raw)
		concat.WriteString(rawHash)
		channel, err := store.DefaultObsChannel(ev.EventType, "")
		if err != nil {
			return nil, err
		}
		in := store.EvidenceCaptureInput{
			EventUID: ev.EventUID, SourceID: ev.SourceID, SourceKind: "hook",
			Generation: ev.Generation, Seq: ev.Seq, OccurredAtNS: ev.OccurredAtNS,
			SessionID: ev.SessionID, Project: ev.Project, Harness: ev.Harness,
			EventType: ev.EventType, Channel: channel, ParserVersion: ev.ParserVersion,
			ProposalEligible: ev.ProposalEligible, Summary: eventSummary(ev),
			Fidelity: string(ev.Fidelity), Adapter: ev.Harness,
			ArchiveHash: seg.hash, ArchivePath: seg.path,
			RawRecordHash: rawHash, ByteSize: seg.size,
		}
		if i == 0 {
			in.RawCount = len(pending)
			in.ToSeq = pending[len(pending)-1].Seq
		} else {
			in.SkipArchiveLedger = true
		}
		ins = append(ins, in)
	}
	ins[0].RawHashConcat = concat.String()

	recs, _, err := e.st.CaptureEvidenceBatch(ins)
	if err != nil {
		spoolPath, serr := e.writeSpoolBatch(pending)
		if serr != nil {
			return nil, errors.Join(fmt.Errorf("批量写账失败: %w", err), fmt.Errorf("批量落 spool 失败: %w", serr))
		}
		return nil, fmt.Errorf("批量写账失败: %w（归档已保留：%s；已落 spool：%s）", err, seg.path, spoolPath)
	}
	for _, rec := range recs {
		refs = append(refs, toRef(rec))
	}
	return refs, nil
}

func (e *Engine) capture(ev RawEvent, allowSpool bool) (Ref, error) {
	ev, err := normalizeEvent(ev)
	if err != nil {
		return Ref{}, err
	}

	// 先只读判重：命中就不必再分配序号/写新 segment，也不会留下孤儿归档。
	// 库不可用时，只有显式给了 gen+seq 才继续（这正是「DB 失败保留归档 + spool」
	// 要覆盖的场景）。
	if rec, ok, err := e.st.LookupEvidence(ev.EventUID, ev.SourceID, ev.Generation, ev.Seq); err != nil {
		if ev.Generation == 0 || ev.Seq <= 0 {
			return Ref{}, fmt.Errorf("查证据身份失败: %w", err)
		}
	} else if ok {
		rawHash := sha256Hex(ev.Raw)
		// 重放时顺手校验归档：文件损坏但字节一致 → 用库里的身份与原始字节原子重建。
		if rec.RawRecordHash == rawHash {
			ev.Generation, ev.Seq = rec.Generation, rec.Seq
			ev.SessionID, ev.Project, ev.Harness = rec.SessionID, rec.Project, rec.Harness
			ev.EventType, ev.ParserVersion = rec.EventType, rec.ParserVersion
			ev.OccurredAtNS, ev.ProposalEligible = rec.OccurredAtNS, rec.ProposalEligible
			seg, aerr := e.writeArchive(ev)
			if aerr != nil {
				return Ref{}, fmt.Errorf("校验归档失败: %w", aerr)
			}
			if seg.hash != rec.ArchiveHash {
				return Ref{}, fmt.Errorf("归档无法按库内身份重建：算出 %s，账本 %s", seg.hash, rec.ArchiveHash)
			}
		}
		return toRef(rec), nil
	}

	// 身份没给全才读库；显式 gen+seq 时即便库暂时不可用也先把字节归档下来。
	if ev.Generation == 0 || ev.Seq <= 0 {
		head, _, err := e.st.EvidenceSourceHead(ev.SourceID)
		if err != nil {
			return Ref{}, fmt.Errorf("读证据源水位失败: %w", err)
		}
		if ev.Generation == 0 {
			ev.Generation = head.Generation
		}
		if ev.Seq <= 0 {
			ev.Seq = head.LastSeq + 1
		}
	}

	rawHash := sha256Hex(ev.Raw)
	summary := eventSummary(ev)
	seg, err := e.writeArchive(ev)
	if err != nil {
		// 归档目录不可写（只读挂载/权限/磁盘满）同样不能丢事件：与「写账失败」
		// 一样落到 spool，等故障恢复后由 DrainSpool 重新归档 + 入库。
		// 此时 DB 还没写，spool 是唯一副本，重放不会产生重复。
		werr := fmt.Errorf("归档原始证据失败: %w", err)
		if !allowSpool {
			return Ref{}, werr
		}
		spoolPath, spoolErr := e.writeSpool(ev)
		if spoolErr != nil {
			return Ref{}, errors.Join(werr, fmt.Errorf("落 spool segment 失败: %w", spoolErr))
		}
		return Ref{}, fmt.Errorf("%w（已落 spool：%s）", werr, spoolPath)
	}

	channel, err := store.DefaultObsChannel(ev.EventType, "")
	if err != nil {
		return Ref{}, err
	}
	rec, _, err := e.st.CaptureEvidence(store.EvidenceCaptureInput{
		EventUID: ev.EventUID, SourceID: ev.SourceID, SourceKind: "hook",
		Generation: ev.Generation, Seq: ev.Seq, OccurredAtNS: ev.OccurredAtNS,
		SessionID: ev.SessionID, Project: ev.Project, Harness: ev.Harness,
		EventType: ev.EventType, Channel: channel, ParserVersion: ev.ParserVersion,
		ProposalEligible: ev.ProposalEligible, Summary: summary,
		Fidelity: string(ev.Fidelity), Adapter: ev.Harness,
		ArchiveHash: seg.hash, ArchivePath: seg.path, RawRecordHash: rawHash,
		RawHashConcat: rawHash, ByteSize: seg.size, RawCount: 1,
	})
	if err != nil {
		if !allowSpool {
			return Ref{}, err
		}
		spoolPath, spoolErr := e.writeSpool(ev)
		if spoolErr != nil {
			return Ref{}, errors.Join(err, fmt.Errorf("落 spool segment 失败: %w", spoolErr))
		}
		return Ref{}, fmt.Errorf("%w（归档已保留：%s；已落 spool：%s）", err, seg.path, spoolPath)
	}
	return toRef(rec), nil
}

// NextBundle 取最老未消费源的一段连续窗口。没有可出的窗口时返回 (nil, nil)。
func (e *Engine) NextBundle(limit int, maxBytes int64) (*Bundle, error) {
	if limit <= 0 {
		limit = DefaultBundleLimit
	}
	if maxBytes <= 0 {
		maxBytes = DefaultBundleBytes
	}
	rec, err := e.st.NextEvidenceBundle(limit, maxBytes)
	if err != nil {
		if errors.Is(err, store.ErrEvidenceCursorConflict) {
			return nil, nil
		}
		return nil, err
	}
	if rec == nil {
		return nil, nil
	}
	return &Bundle{
		ID: rec.ID, SourceID: rec.SourceID, Generation: rec.Generation,
		FromSeqExclusive: rec.FromSeqExclusive, ToSeqInclusive: rec.ToSeqInclusive,
		EvidenceIDs: rec.EvidenceIDs, EvidenceHash: rec.EvidenceHash,
		SourceTip: rec.SourceTip, Status: rec.Status, Attempt: rec.Attempt,
	}, nil
}

// ListEvidence 返回 Bundle 内的证据引用。
func (e *Engine) ListEvidence(bundleID string) ([]Ref, error) {
	recs, err := e.st.ListEvidenceRecords(bundleID)
	if err != nil {
		return nil, err
	}
	out := make([]Ref, 0, len(recs))
	for _, rec := range recs {
		ref := toRef(rec)
		if ref.SummaryRef != "" {
			line, err := store.ReadSummaryLine(e.contentRoot, ref.SummaryRef, ref.SummaryHash)
			if err != nil {
				return nil, err
			}
			ref.Summary = line.Summary
		}
		out = append(out, ref)
	}
	return out, nil
}

// RotateSource 轮转证据源（generation+1，序号归零）；有未消费证据时拒绝。
func (e *Engine) RotateSource(sourceID string) (int, error) {
	return e.st.RotateEvidenceSource(sourceID)
}

func toRef(rec store.EvidenceRecord) Ref {
	return Ref{
		EventUID: rec.EventUID, SourceID: rec.SourceID, Generation: rec.Generation,
		Seq: rec.Seq, OccurredAtNS: rec.OccurredAtNS, SessionID: rec.SessionID,
		Project: rec.Project, Harness: rec.Harness, EventType: rec.EventType,
		ArchiveHash: rec.ArchiveHash, RawRecordHash: rec.RawRecordHash,
		RawLocator: rec.RawLocator, Summary: rec.Summary,
		SummaryRef: rec.SummaryRef, SummaryHash: rec.SummaryHash, PayloadBytes: rec.PayloadBytes,
		ParserVersion:    rec.ParserVersion,
		ProposalEligible: rec.ProposalEligible, Fidelity: Fidelity(rec.Fidelity),
	}
}

// resolveFidelity 为空 Fidelity 按事实源 Raw 是否有可见内容兜底。
// 有内容 → full，无内容（含纯空白）→ none；结果只落 observations.meta_json。
func resolveFidelity(raw []byte) Fidelity {
	if strings.TrimSpace(string(raw)) != "" {
		return FidelityFull
	}
	return FidelityNone
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// summarizeRaw 给 canonical observation 一个有界摘要。
//
// 原始字节仍是唯一事实来源，摘要只用于检索与展示：折叠空白、去掉控制字符、
// 截到 512 字节（按 rune 边界回退）。
//
// 空内容返回空摘要，绝不回落到事件类型（"stop" / "session-end"）或 "evidence"
// 这类占位字面量：事件名不是内容（design-capture §0/§4.3）；observations.event
// 列已经记录事件类型；FidelityNone / 空 Raw 已经表达「无正文」。再把事件名塞进
// 摘要只会把伪造内容当正文展示给使用者。eventType 参数保留只为固定调用点签名
// （engine.Capture 仍传 ev.EventType），本函数不再消费它。
// eventSummary 生成查询源摘要。SummaryOverride 非空时优先用它：
// 归档 Raw 一个字节都不动，只是展示与提案输入换成清洗过的用户原话。
func eventSummary(ev RawEvent) string {
	if s := strings.TrimSpace(ev.SummaryOverride); s != "" {
		return summarizeRaw([]byte(s), ev.EventType)
	}
	return summarizeRaw(ev.Raw, ev.EventType)
}

func summarizeRaw(raw []byte, _ string) string {
	s := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, string(raw))
	s = strings.Join(strings.Fields(s), " ")
	const max = 512
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}
