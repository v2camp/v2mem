// Package store 是 v2mem 的本地记忆仓库：SQLite 单文件 + FTS5 全文检索。
//
// 设计约束：
//   - 零外部服务、零 CGO（驱动用 modernc.org/sqlite，纯 Go 转译）
//   - 写入路径必须便宜：只做 hash 去重 + FTS5 索引
//   - 检索必须快：<10ms，只走 FTS5，不依赖任何模型
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/v2camp/v2mem/internal/similarity"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// Store 持有一个到本地记忆库的连接。
type Store struct {
	db              *sql.DB
	path            string
	summaryExternal bool         // 迁移完成后 fts_obs 是独立表，JOIN 用 obs_id 而非 rowid
	syn             *SynonymDict // 同义词展开词典；nil = 未启用（文件缺失或 MEM_SYN_DICT=0）
}

// DefaultPath 返回默认库路径：~/.v2mem/mem.db。
// 数据与代码分离——绝不放在代码目录里，避免被 git clean 或删库带走。
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "mem.db"
	}
	return filepath.Join(home, ".v2mem", "mem.db")
}

// OpenReadOnly 以 `mode=ro` 打开既有库，供只读子命令使用（如 `mem eval distill`）。
//
// 不能用 Open：它会 MkdirAll、建表、跑迁移、写 db_meta 写者戳——库不存在时还会
// 创建一个空库。巡检每 12h 跑一次，用 Open 等于把「只读巡检」变成周期性写者，
// 而库不存在时静默建空库再判「断链」比直接报错更难诊断。
//
// 只可用于纯 SELECT 的方法（SummarizeDistillRuns 等）；在这个 Store 上写会拿到
// SQLITE_READONLY，属于误用而非运行时状况。语义与 backup.go 的 VerifyBackup 一致。
func OpenReadOnly(path string) (*Store, error) {
	if path == "" {
		path = DefaultPath()
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("只读打开失败（库不存在或无权限）: %w", err)
	}
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", "ro")
	u.RawQuery = q.Encode()

	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("只读打开失败: %w", err)
	}
	// busy_timeout 是连接本地设置，不写库；并发写者持锁时让 SELECT 等一下而不是立刻报错。
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		db.Close()
		return nil, fmt.Errorf("设置 busy_timeout 失败: %w", err)
	}
	return &Store{db: db, path: path}, nil
}

// Open 打开（必要时创建）记忆库并建表。
func Open(path string) (*Store, error) {
	if path == "" {
		path = DefaultPath()
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建数据目录失败: %w", err)
		}
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}

	// WAL：单写者 + 多读者，支撑多工具并发；busy_timeout 避免瞬时锁冲突。
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA foreign_keys=ON",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("执行 %s 失败: %w", pragma, err)
		}
	}

	if _, err := db.Exec(schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("建表失败: %w", err)
	}
	// 版本台账：确认「这个库不是更新版本写的」之后再动结构。
	//
	// 位置在建表之后、各 ensureColumn 迁移之前：库比当前二进制新时立刻退出，
	// 不拿旧假设去 ALTER 别人的表（旧二进制 `ensureColumn` 的 DDL 可能与新 schema
	// 冲突，那种失败比「拒绝打开」难诊断得多）。
	// 首次打戳发生在迁移之前**无害**：迁移是无条件幂等执行的，不靠台账跳过任何一步；
	// 台账只回答「谁写过这个库」，不回答「迁移跑到哪了」（那是 user_version 的活）。
	if _, err := EnsureWriterStamp(context.Background(), db, BinVersion(), time.Now().Unix()); err != nil {
		db.Close()
		return nil, err
	}
	// source 列是后加的：既有库没有该列，幂等补齐（ALTER 已存在列会报错，先探测）。
	if err := ensureColumn(db, "memories", "source", "TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, fmt.Errorf("迁移 source 列失败: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS ix_mem_source ON memories(source)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("建 source 索引失败: %w", err)
	}
	// provenance 列是后加的：存量行保持 NULL（无溯源），幂等 ALTER。
	if err := ensureColumn(db, "memories", "provenance", "TEXT"); err != nil {
		db.Close()
		return nil, fmt.Errorf("迁移 provenance 列失败: %w", err)
	}
	if err := ensureCaptureSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("迁移 channel/event_id 失败: %w", err)
	}
	if err := ensureColumn(db, "distill_runs", "window_key", "TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, fmt.Errorf("迁移 distill_runs.window_key 失败: %w", err)
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS ux_distill_window
		ON distill_runs(session_id, window_key) WHERE window_key <> ''`); err != nil {
		db.Close()
		return nil, fmt.Errorf("建蒸馏窗口索引失败: %w", err)
	}
	if err := relaxEdgeDstFK(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("迁移 edges.dst 外键失败: %w", err)
	}
	st := &Store{db: db, path: path, summaryExternal: summaryExternalMigrated(db)}
	// 词库加载失败不致命：检索不该因辅助配置坏了而崩。
	_ = st.reloadSynonyms()
	if err := st.backfillSigs(); err != nil {
		db.Close()
		return nil, fmt.Errorf("补齐 MinHash 签名失败: %w", err)
	}
	if err := ensureSummaryExternalSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("补齐外置内容 schema 失败: %w", err)
	}
	if st.summaryExternal {
		if err := ensureStandaloneObsFTS(db); err != nil {
			db.Close()
			return nil, fmt.Errorf("补齐独立观测检索失败: %w", err)
		}
	} else if err := ensureObservationSearch(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("补齐观测检索失败: %w", err)
	}
	if err := ensureEvidenceSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("迁移 Evidence schema 失败: %w", err)
	}
	// schema v4：去掉 distill_runs 旧窗口时代的 UNIQUE(session_id, started_at)。
	// 必须排在 ensureEvidenceSchema 之后：旧库缺 bundle_id 等后加列，先补列再重建。
	if err := ensureDistillRunsSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("迁移 distill_runs schema 失败: %w", err)
	}
	// S10a：复核状态列（schema v3）。补列的那一次顺带回填直写来源，见 ensureReviewSchema。
	if err := ensureReviewSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("迁移复核 schema 失败: %w", err)
	}
	// S14：大库热点索引（docs/design-storage-layering.md §9）。存量库在
	// ensureColumn 补齐 source_id / bundle_id 等后加列之前建索引会失败，
	// 所以全部经这里幂等补齐，schema.sql 里只放列随表原生的那部分。
	if err := ensurePerfIndexes(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("补齐热点索引失败: %w", err)
	}
	return st, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Path() string { return s.path }

// DB 返回底层连接，仅供只读评测/诊断做纯查询（eval flow、巡检）。
//
// 写路径必须经 Store 的方法：事务、证据链、幂等键都在那里，绕过它会破坏口径。
// 需要写入的场景一律不走这个入口。
func (s *Store) DB() *sql.DB { return s.db }

// ensureColumn 幂等地给表补列：列已存在则不动，否则 ALTER 加上。
// 用途：后加的列（如 source）不能影响既有库的打开。
func ensureColumn(db *sql.DB, table, column, ddl string) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	exists := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == column {
			exists = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err = db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, ddl))
	return err
}

// ensurePerfIndexes 幂等补齐 S14 的大库热点索引（docs/design-storage-layering.md §9）。
//
// 每条索引都由 test/perf 的基准证明 ≥20% 提速才落地（没有测量就不加索引），
// 红绿用例见 perf_index_test.go。ix_obs_source_seq 与 ix_distill_bundle 的列
// （source_id / bundle_id）是后加列，存量库必须等 ensureColumn 补完列再建，
// 因此只放这里，不进 schema.sql；其余四条两处都有，保证新旧库拿到的形状一致。
// 存量库建索引在 Open 的独立事务里逐条执行：SQLite 的 CREATE INDEX 会短暂持写锁，
// 大库上预计秒级（见 §9 的风险记录），busy_timeout 已有 5s 余量。
func ensurePerfIndexes(db *sql.DB) error {
	for _, stmt := range []string{
		// 场景 5（复核摘要）：每条记忆取最近一条 model-auto 裁决的子查询，
		// 20k 裁决账上逐行全表扫是 3.4s/次的元凶。
		`CREATE INDEX IF NOT EXISTS ix_commit_memory_actor
			ON commit_decisions(memory_id, actor, created_at)`,
		// 场景 8（mem gc --retention）：引用保护按 evidence_id 反查候选/记忆证据。
		`CREATE INDEX IF NOT EXISTS ix_cand_evidence_evidence
			ON candidate_evidence(evidence_id)`,
		`CREATE INDEX IF NOT EXISTS ix_mem_evidence_evidence
			ON memory_evidence(evidence_id)`,
		// 场景 8：NOT EXISTS dr.bundle_id 逐 Bundle 全表扫 distill_runs。
		`CREATE INDEX IF NOT EXISTS ix_distill_bundle
			ON distill_runs(bundle_id)`,
		// 场景 4（证据出窗）：按 (source_id, generation, seq) 取连续窗口。
		// 部分索引 ux_obs_source_seq 因 LEFT JOIN 计划不被选中，需要一份全列索引。
		`CREATE INDEX IF NOT EXISTS ix_obs_source_seq
			ON observations(source_id, source_generation, source_seq)`,
		// 候而不加：ix_evbundle_status_created(evidence_bundles(status, created_at))
		// 在 3k Bundle 规模下 S1/S3 提速 <20%（12ms→12ms / 1ms→1ms），写放大不值。
	} {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// ensureCaptureSchema 给旧库补 channel / event_id。
//
// event_id 的部分唯一索引不能写进 schema.sql：旧库还没有这一列时，
// 建表脚本会先于 ALTER 执行，索引会直接让 Open 失败。
func ensureCaptureSchema(db *sql.DB) error {
	cols := []struct{ table, column, ddl string }{
		{"memories", "channel", "TEXT NOT NULL DEFAULT ''"},
		{"observations", "channel", "TEXT NOT NULL DEFAULT ''"},
		{"observations", "event_id", "TEXT NOT NULL DEFAULT ''"},
		{"candidates", "channel", "TEXT NOT NULL DEFAULT ''"},
		{"candidates", "attributed_to", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range cols {
		if err := ensureColumn(db, c.table, c.column, c.ddl); err != nil {
			return err
		}
	}
	_, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS ux_obs_event
		ON observations(event_id) WHERE event_id <> ''`)
	return err
}

// relaxEdgeDstFK 拆掉 edges.dst → memories 的外键。
//
// derived_from 的对端是候选 id，不是记忆。src 仍引用 memories 并级联删除。
// 新库的 schema 已经是这个形状；这里只改第一波建出来的旧表。
func relaxEdgeDstFK(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA foreign_key_list(edges)`)
	if err != nil {
		return err
	}
	dstFK := false
	for rows.Next() {
		var id, seq int
		var table, from, to, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &seq, &table, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			rows.Close()
			return err
		}
		if from == "dst" {
			dstFK = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if !dstFK {
		return nil
	}

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`)
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		return err
	}
	stmts := []string{
		`CREATE TABLE edges_dst_relaxed (
		  src TEXT NOT NULL REFERENCES memories(id) ON DELETE CASCADE,
		  dst TEXT NOT NULL,
		  rel TEXT NOT NULL,
		  valid_from INTEGER,
		  valid_to INTEGER,
		  PRIMARY KEY (src, dst, rel)
		)`,
		`INSERT INTO edges_dst_relaxed(src, dst, rel, valid_from, valid_to)
		 SELECT src, dst, rel, valid_from, valid_to FROM edges`,
		`DROP TABLE edges`,
		`ALTER TABLE edges_dst_relaxed RENAME TO edges`,
	}
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			_, _ = conn.ExecContext(ctx, `ROLLBACK`)
			return err
		}
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err
}

// ---------- 归一化与哈希 ----------

func normalize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Join(strings.Fields(s), " ") // 折叠所有空白
	s = strings.TrimRight(s, "。．.!！?？;；,，:：")
	return s
}

// HashOf 返回归一化内容的 sha256，用于「相同知识覆盖」。
func HashOf(content string) string {
	sum := sha256.Sum256([]byte(normalize(content)))
	return hex.EncodeToString(sum[:])
}

// ---------- 中文索引 ----------
//
// FTS5 自带分词器都不适用于中文：unicode61 把整串汉字当成单个 token；
// trigram 有 3 字符下限，二字词（目录/路径/配置）永远查不到。
// 这里自建索引：连续汉字切成一元组 + 二元组，拉丁/数字按词保留。
// 一元组支撑单字查询，二元组支撑词组的精确匹配。

func isHan(r rune) bool { return unicode.Is(unicode.Han, r) }

// scanTokens 把文本切成 (汉字串, 拉丁数字串) 交替的片段序列。
func scanTokens(s string, onHan func([]rune), onWord func([]rune)) {
	var han, word []rune
	flushHan := func() {
		if len(han) > 0 {
			onHan(han)
			han = han[:0]
		}
	}
	flushWord := func() {
		if len(word) > 0 {
			onWord(word)
			word = word[:0]
		}
	}
	for _, r := range strings.ToLower(s) {
		switch {
		case isHan(r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word = append(word, r)
		default:
			flushHan()
			flushWord()
		}
	}
	flushHan()
	flushWord()
}

// indexText 生成 content_idx：汉字展开为一元组+二元组，拉丁/数字原样成词。
func indexText(s string) string {
	var toks []string
	scanTokens(s,
		func(han []rune) {
			for i := range han { // 一元组：支撑单字查询
				toks = append(toks, string(han[i]))
			}
			for i := 0; i+1 < len(han); i++ { // 二元组：支撑词组精确匹配
				toks = append(toks, string(han[i:i+2]))
			}
		},
		func(word []rune) { toks = append(toks, string(word)) },
	)
	return strings.Join(toks, " ")
}

// queryExpr 把用户输入编译成 FTS5 MATCH 表达式。
// 语义：词组内部 AND（精确），词组之间 OR（记忆检索以召回优先，靠 bm25 排序）。
// 所有词都用 strconv.Quote 包成字面量，避免特殊字符破坏 FTS5 语法。
// queryExprBroad 把所有 term 用 OR 连接，交给 bm25 排序。
//
// 它是精确表达式空手时的退化形式。为什么不能默认用它：多词查询会失去
// 「都要出现」的约束，精度下降。所以策略是「先精确、空手才放宽」。
func queryExprBroad(q string) string {
	var terms []string
	scanTokens(q,
		func(han []rune) {
			if len(han) == 1 {
				terms = append(terms, strconv.Quote(string(han)))
				return
			}
			for i := 0; i+1 < len(han); i++ {
				terms = append(terms, strconv.Quote(string(han[i:i+2])))
			}
		},
		func(word []rune) {
			terms = append(terms, strconv.Quote(string(word))+"*")
		},
	)
	return strings.Join(terms, " OR ")
}

func queryExpr(q string) string {
	var groups []string
	scanTokens(q,
		func(han []rune) {
			var terms []string
			if len(han) == 1 {
				terms = append(terms, strconv.Quote(string(han)))
			} else {
				for i := 0; i+1 < len(han); i++ {
					terms = append(terms, strconv.Quote(string(han[i:i+2])))
				}
			}
			groups = append(groups, "("+strings.Join(terms, " AND ")+")")
		},
		func(word []rune) {
			groups = append(groups, strconv.Quote(string(word))+"*") // 前缀匹配
		},
	)
	return strings.Join(groups, " OR ")
}

func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// ---------- M5b-0 模糊检索：MinHash 签名 ----------
//
// 检索侧用与 consolidate 同一套签名（字符 3-gram + MinHash）估计查询与记忆的
// Jaccard，找回「措辞不同但说同一件事」的候选，再与 BM25 结果做 RRF 融合
// （DESIGN.md §13.4）。签名必须跨进程可复现，故用定长小端编码存储。

func encodeSig(sig similarity.Signature) []byte {
	out := make([]byte, 8*len(sig))
	for i, v := range sig {
		binary.LittleEndian.PutUint64(out[i*8:], v)
	}
	return out
}

func decodeSig(b []byte) similarity.Signature {
	sig := make(similarity.Signature, len(b)/8)
	for i := range sig {
		sig[i] = binary.LittleEndian.Uint64(b[i*8:])
	}
	return sig
}

// backfillSigs 给缺签名的记忆补齐签名。Add 已写签名，这里覆盖的是
// import 直插等绕开 Add 的路径；首次 Open 后不再有缺失行，开销归零。
func (s *Store) backfillSigs() error {
	rows, err := s.db.Query(
		`SELECT m.id, m.content FROM memories m
		  WHERE NOT EXISTS (SELECT 1 FROM mem_sigs ms WHERE ms.memory_id = m.id)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type missing struct{ id, content string }
	var list []missing
	for rows.Next() {
		var x missing
		if err := rows.Scan(&x.id, &x.content); err != nil {
			return err
		}
		list = append(list, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range list {
		if _, err := s.db.Exec(
			`INSERT OR IGNORE INTO mem_sigs(memory_id, sig) VALUES (?, ?)`,
			x.id, encodeSig(similarity.Sign(x.content))); err != nil {
			return err
		}
	}
	return nil
}

// ---------- 写入 ----------

// AddInput 是写入一条记忆的参数。
type AddInput struct {
	Content    string            // 原子事实，不是文档
	Kind       string            // preference|decision|pitfall|task|fact
	Project    string            // 工程标记
	Tool       string            // claude-code|workbuddy|cursor|cli
	Device     string            // 来源设备，默认取 hostname
	Source     string            // human|llm|ingest|harness-summary|bench|test（写侧治理；空回填 human）
	Channel    string            // user|agent|tool|import；空则按 source 取默认。与 source 并存
	Tags       map[string]string // 多机/多工具/多工程标记
	Salience   float64           // 重要性 0..1
	TTL        time.Duration     // 硬过期，0 表示不过期
	Provenance *Provenance       // 内容级溯源（源文件/行/预览）；nil = 无溯源
}

// Provenance 描述一条记忆的内容级来源（来源文件+锚点），用于资产联动与词库反查。
// 以紧凑 JSON 存入 memories.provenance。设计见 docs/design-provenance.md。
type Provenance struct {
	File    string `json:"file"`              // 源文件相对路径（相对工程根）
	Line    int    `json:"line,omitempty"`    // 锚点行号，无则省略
	Source  string `json:"source,omitempty"`  // 溯源类型：asset/session/query…
	Preview string `json:"preview,omitempty"` // 源片段预览，一眼可读
}

// provenanceJSON 序列化 Provenance 为紧凑 JSON；nil 返回 ""（存 NULL，即无溯源）。
func provenanceJSON(p *Provenance) string {
	if p == nil {
		return ""
	}
	b, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	return string(b)
}

// parseProvenance 把 memories.provenance 列的 JSON 反序列化为结构体；空串返回 nil。
func parseProvenance(s string) *Provenance {
	if s == "" {
		return nil
	}
	var p Provenance
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return nil
	}
	return &p
}

// nullable 把空字符串转为 NULL（用于可空列；空溯源存 NULL 而非空串，语义清晰）。
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// AddResult 描述写入结果。Created=false 表示命中了「相同知识覆盖」。
type AddResult struct {
	ID      string `json:"id"`
	Created bool   `json:"created"`
	Hash    string `json:"hash"`
}

// Add 写入一条记忆。已存在相同（hash, project）时执行覆盖而非新增。
func (s *Store) Add(in AddInput) (*AddResult, error) {
	in.Content = strings.TrimSpace(in.Content)
	if in.Content == "" {
		return nil, errors.New("内容为空")
	}
	if in.Kind == "" {
		in.Kind = "fact"
	}
	if in.Salience <= 0 {
		in.Salience = 0.5
	}
	if in.Device == "" {
		in.Device, _ = os.Hostname()
	}
	// 写侧治理：来源无标记时回填 human（兼容 CLI 直调），保证统计可归类。
	if in.Source == "" {
		in.Source = "human"
	}
	ch, err := DefaultChannel(in.Channel, in.Source)
	if err != nil {
		return nil, err
	}
	in.Channel = ch

	h := HashOf(in.Content)
	idx := indexText(in.Content)
	now := time.Now().Unix()
	var expires any // nil → 不过期
	if in.TTL > 0 {
		expires = time.Now().Add(in.TTL).Unix()
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// 直写默认视为人工已审核（design-data-lifecycle §6.4）：这是「直接写最终记忆」的
	// 显式通道，不该再进复核摘要。非直写来源（如测试里显式传 distill-accept）保持未审核。
	direct := isDirectWriteSource(in.Source)
	reviewState, reviewedAt, reviewedBy := ReviewStateNone, int64(0), ""
	if direct {
		reviewState, reviewedAt, reviewedBy = ReviewStateConfirmed, now, in.Source
	}

	var id string
	var curReview, curBy string
	var curAt int64
	err = tx.QueryRow(
		`SELECT id, review_state, reviewed_at, reviewed_by FROM memories WHERE content_hash = ? AND project = ?`,
		h, in.Project,
	).Scan(&id, &curReview, &curAt, &curBy)

	created := false
	provJSON := provenanceJSON(in.Provenance)
	switch {
	case err == nil:
		// 相同知识覆盖：刷新时间戳、累加命中、salience 取较大值。
		// provenance 仅当本次提供了新溯源时才覆盖，否则保留原有（COALESCE NULL）。
		// 审核状态同理：已撤回/已修正的行保持原状——覆盖正文不等于重新审核，
		// 默默把 withdrawn 改回 confirmed 会把人工撤回的决定擦掉。
		if !(curReview == ReviewStateNone && direct) {
			reviewState, reviewedAt, reviewedBy = curReview, curAt, curBy
		}
		if _, err = tx.Exec(
			`UPDATE memories SET content = ?, content_idx = ?, updated_at = ?, last_seen_at = ?,
			        access_count = access_count + 1, salience = MAX(salience, ?),
			        expires_at = ?, origin_tool = ?, source = ?
			        , provenance = COALESCE(?, provenance)
			        , review_state = ?, reviewed_at = ?, reviewed_by = ?
			 WHERE id = ?`,
			in.Content, idx, now, now, in.Salience, expires, in.Tool, in.Source,
			nullable(provJSON), reviewState, reviewedAt, reviewedBy, id,
		); err != nil {
			return nil, err
		}
	case errors.Is(err, sql.ErrNoRows):
		created = true
		id = newID()
		if _, err = tx.Exec(
			`INSERT INTO memories
			   (id, content, content_idx, kind, content_hash, project, salience,
			    created_at, updated_at, last_seen_at, expires_at,
			    origin_device, origin_tool, source, channel, provenance, access_count,
			    review_state, reviewed_at, reviewed_by)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,?,?,?)`,
			id, in.Content, idx, in.Kind, h, in.Project, in.Salience,
			now, now, now, expires, in.Device, in.Tool, in.Source, in.Channel, nullable(provJSON),
			reviewState, reviewedAt, reviewedBy,
		); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}

	for k, v := range in.Tags {
		if _, err = tx.Exec(
			`INSERT OR IGNORE INTO tags(memory_id, key, value) VALUES (?,?,?)`, id, k, v,
		); err != nil {
			return nil, err
		}
	}

	// M5b-0：签名与内容同事务写入（覆盖分支也随新内容更新）。
	if _, err = tx.Exec(
		`INSERT OR REPLACE INTO mem_sigs(memory_id, sig) VALUES (?, ?)`,
		id, encodeSig(similarity.Sign(in.Content)),
	); err != nil {
		return nil, err
	}

	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &AddResult{ID: id, Created: created, Hash: h}, nil
}

// ---------- 检索 ----------

// SearchQuery 是检索参数。
type SearchQuery struct {
	Query   string            // FTS5 MATCH 表达式
	Project string            // 空表示不限
	Kind    string            // 空表示不限
	Tags    map[string]string // 标记过滤：AND 语义，需全部满足
	Scope   string            // ""|"all" 不限工程；"current" = 当前工程 + 全局（project 为空）；"global" = 只要全局
	// NoBroadFallback 关闭「精确无命中时退化为全 OR」的行为（调试/对照用）
	NoBroadFallback bool
	// NoFuzzy 关闭模糊检索（MinHash + RRF 融合，调试/对照用）。默认开启。
	NoFuzzy bool
	Limit   int
	// Layer 选择检索哪一层。空和 memory 只查已定记忆（默认，hook 注入用这个）。
	// observation 只查会话痕迹。both 两层都查，命中带 Layer。
	// recent 是 observation 的别名，all 是 both 的别名。
	Layer string
}

// Hit 是一条检索结果。
type Hit struct {
	ID           string  `json:"id"`
	Content      string  `json:"content"`
	SummaryRef   string  `json:"-"`
	SummaryHash  string  `json:"-"`
	PayloadBytes int     `json:"-"`
	Kind         string  `json:"kind"`
	Project      string  `json:"project"`
	Salience     float64 `json:"salience"`
	UpdatedAt    int64   `json:"updated_at"`
	// Layer 标出命中来自哪一层。默认的记忆检索留空，避免旧输出多一个字段。
	// observation 与 both 会写成 memory 或 observation。
	Layer string `json:"layer,omitempty"`
	// Rank 是排序分：单路（无模糊检索）时为 bm25（越小越相关）；
	// 融合后为 RRF 名次（1 起，越小越相关）。语义方向始终一致。
	Rank float64 `json:"rank"`
	// Score 是融合总分：加权 RRF 按「本次真正产出结果的流」归一化后的值，越大越相关，
	// 与 Rank 互为反序。只有走过融合的记忆检索才填，痕迹层与未融合路径留空。
	Score float64 `json:"score,omitempty"`
	// Signals 记录各路召回对本条的贡献，用途是回答「这条凭什么排在这里」：
	// 只有 broad 贡献的条目不该盖过精确命中，排序异常时先看这里而不是反推名次。
	// 三项已按同一分母归一化，之和即 Score。
	Signals *HitSignals `json:"signals,omitempty"`
	// Decayed 是 salience 按 Ebbinghaus 曲线算到「此刻」的派生分，只用于排序。
	//
	// 为什么不写回 memories.salience：没有 last_decayed_at 列，写回会以「已衰减值」
	// 为下一次的起点而重复衰减；且 sync 的归并是 MAX(salience, ?)，任何一次重复
	// 写入或对端同步都会把衰减结果抬回旧值（见 decay.go 顶部三条理由）。
	//
	// 为什么单独成字段而不覆盖 Salience：cmd/mem/notes.go 用 Salience >= 0.8 判
	// 「硬规则」，派生分若写进那个字段，全局红线会随时间静默消失。
	Decayed float64 `json:"decayed,omitempty"`
}

// HitSignals 是一条命中在一条召回路上的贡献分。字段缺省表示该路没有召回这条，
// 而不是召回了但得零分——两者的区别正是排查排序时最需要的信息。
type HitSignals struct {
	Precise float64 `json:"precise,omitempty"`
	Broad   float64 `json:"broad,omitempty"`
	Fuzzy   float64 `json:"fuzzy,omitempty"`
}

// CanonicalLayer 把层名收成 memory、observation、both 之一。
func CanonicalLayer(s string) (string, error) {
	switch strings.TrimSpace(strings.ToLower(s)) {
	case "", "memory":
		return "memory", nil
	case "observation", "recent":
		return "observation", nil
	case "both", "all":
		return "both", nil
	default:
		return "", fmt.Errorf("未知 layer %q（可选 memory|observation|both）", s)
	}
}

// interleaveLayers 把两层结果交错到 limit 条。记忆在前，痕迹紧跟，
// 避免其中一层占满限额后另一层完全看不见。
func interleaveLayers(mem, obs []Hit, limit int) []Hit {
	if limit <= 0 {
		limit = 10
	}
	out := make([]Hit, 0, limit)
	for i := 0; len(out) < limit && (i < len(mem) || i < len(obs)); i++ {
		if i < len(mem) {
			h := mem[i]
			h.Layer = "memory"
			out = append(out, h)
			if len(out) == limit {
				break
			}
		}
		if i < len(obs) {
			h := obs[i]
			h.Layer = "observation"
			out = append(out, h)
		}
	}
	return out
}

// Search 按层检索。默认只查已定记忆。observation 查会话痕迹，both 两层交错。
//
// 记忆管线：精确（bm25）、放宽（全 OR + bm25）、模糊（MinHash 签名估计 Jaccard）
// 三路常开，各自出候选池后加权 RRF 融合，且精确命中一律前置（§15.5）。
// 精度由「权重 + 精确前置」保证，召回由三路叠加保证，两者不再互相牺牲。
// 痕迹层只用同一套 FTS 表达式，不做 MinHash，也不把候选或推测写进 memories。
// bm25 返回负值，ORDER BY rank ASC 即「最相关在前」。
func (s *Store) Search(q SearchQuery) ([]Hit, error) {
	layer, err := CanonicalLayer(q.Layer)
	if err != nil {
		return nil, err
	}
	q.Layer = layer
	if layer == "observation" {
		return s.searchObservations(q)
	}
	hits, err := s.searchMemories(q)
	if err != nil || layer == "memory" {
		return hits, err
	}
	obsQ := q
	obsQ.Kind = ""
	obsQ.Tags = nil
	obs, err := s.searchObservations(obsQ)
	if err != nil {
		return nil, err
	}
	return interleaveLayers(hits, obs, q.Limit), nil
}

// searchMemories 三路常开召回，融合后截断到 limit。
//
// 三路各自独立出候选池：precise（词组内 AND）、broad（全 OR）、fuzzy（MinHash）。
// 旧的「精确空手才放宽」把 broad 当成精确的兜底，代价是「精确只中 1 条、broad 本该
// 补足 10 条」时结果直接只剩 1 条——精度优先被当成了召回塌陷的借口。现在把召回与
// 排序拆开：三路都进池负责召回，加权 RRF 负责排序，精度由权重与「精确命中前置」保证。
//
// TODO(痕迹层)：observation 仍走「精确 + 空手才 broad」的旧路径（observe.go 的
// searchObservations），本次未同步改造。痕迹层要与记忆层同一套融合语义需要单独任务。
//
// 注：SearchQuery.NoBroadFallback 沿用旧字段名，在这里的语义已变为「关闭 broad 路」。
func (s *Store) searchMemories(q SearchQuery) ([]Hit, error) {
	q.Query = strings.TrimSpace(q.Query)
	if q.Query == "" {
		return nil, errors.New("查询为空")
	}
	q.Query = s.ExpandQuery(q.Query, q.Project)
	expr := queryExpr(q.Query)
	if expr == "" {
		return nil, errors.New("查询不含可检索内容（需至少含一个汉字或字母数字）")
	}
	if q.Limit <= 0 {
		q.Limit = 10
	}
	now := time.Now().Unix()

	// 每路先取 limit*factor 条入池，融合后再截断到 limit。
	// 各路的 bm25 / Jaccard 名次不同源，若只取 limit 条，「单路排名靠后、但多路同时
	// 命中」的条目会在融合前就被砍掉，融合也就失去了交叉名次的意义。
	pool := q
	pool.Limit = q.Limit * recallPoolFactor

	precise, err := s.searchWith(expr, pool, now)
	if err != nil {
		return nil, err
	}
	streams := []recallStream{{name: streamPrecise, weight: weightPrecise, hits: precise}}

	// broad 常开：只要它比精确表达式更宽就独立召回，不再等精确空手。
	// 外面那层括号让 OR 表达式作为一个整体参与 MATCH 的分组；
	// 单字查询时两者等价（"(" + t + ")" == expr），跳过以免同一路被算两遍。
	if !q.NoBroadFallback {
		if widened := queryExprBroad(q.Query); widened != "" && "("+widened+")" != expr {
			broad, err := s.searchWith("("+widened+")", pool, now)
			if err != nil {
				return nil, err
			}
			streams = append(streams, recallStream{name: streamBroad, weight: weightBroad, hits: broad})
		}
	}

	// M5b-0：查询足够长时才做模糊匹配——短查询的 Jaccard 估计方差不可接受。
	// 模糊路与另两路并行召回，负责「措辞不同但相似」；它的名次从不越过精确命中。
	if !q.NoFuzzy && similarity.EnoughShingles(q.Query) {
		fuzzy, err := s.fuzzySearch(pool, now)
		if err != nil {
			return nil, err
		}
		streams = append(streams, recallStream{name: streamFuzzy, weight: weightFuzzy, hits: fuzzy})
	}

	return capLimit(fuseRecall(streams), q.Limit), nil
}

func capLimit(hits []Hit, n int) []Hit {
	if len(hits) > n {
		return hits[:n]
	}
	return hits
}

// searchWhereParts 构造 Search / fuzzySearch 共用的过滤片段与参数。
// 注意：不含 MATCH 表达式与 LIMIT；两路检索共用同一套可见性/作用域判据，
// 保证模糊候选不会泄漏过滤范围之外的记忆。
func searchWhereParts(q SearchQuery, now int64) ([]string, []any) {
	where := visibilityWhere()
	args := []any{now}

	// 作用域用显式 switch：写成一串布尔判断时「all + 非空 Project」
	// 会落进 Project 分支，使 --scope all 静默失效。
	switch q.Scope {
	case "current":
		// project 为空的记忆视为全局，对所有工程生效
		where = append(where, "(m.project = ? OR m.project = '')")
		args = append(args, q.Project)
	case "global":
		// 只看全局记忆：跨工程硬规则需要能被单独列出，不被工程噪声淹没
		where = append(where, "m.project = ''")
	case "all":
		// 显式跨工程：忽略 Project。CLI 侧会把「--scope all + --project」判为矛盾用法，
		// 以免用户以为过滤生效了而实际没有。
	default:
		if q.Project != "" {
			where = append(where, "m.project = ?")
			args = append(args, q.Project)
		}
	}
	if q.Kind != "" {
		where = append(where, "m.kind = ?")
		args = append(args, q.Kind)
	}
	for k, v := range q.Tags {
		where = append(where, "EXISTS (SELECT 1 FROM tags WHERE memory_id = m.id AND key = ? AND value = ?)")
		args = append(args, k, v)
	}
	return where, args
}

// searchWith 用给定表达式执行一次检索。
func (s *Store) searchWith(expr string, q SearchQuery, now int64) ([]Hit, error) {
	parts, filterArgs := searchWhereParts(q, now)
	where := append([]string{"fts_mem MATCH ?"}, parts...)
	args := append([]any{expr}, filterArgs...)
	args = append(args, q.Limit)

	rows, err := s.db.Query(
		`SELECT m.id, m.content, m.kind, m.project, m.salience, m.updated_at,
		        bm25(fts_mem) AS rank,
		        `+DecaySQLExprFor("m.", now)+` AS decayed
		   FROM fts_mem
		   JOIN memories m ON m.rowid = fts_mem.rowid
		  WHERE `+strings.Join(where, " AND ")+`
		  ORDER BY rank ASC, decayed DESC, m.salience DESC, m.last_seen_at DESC
		  LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.ID, &h.Content, &h.Kind, &h.Project, &h.Salience, &h.UpdatedAt, &h.Rank, &h.Decayed); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// fuzzyFloor 是模糊候选的 Jaccard 下限。
// 归并（0.7）针对近重复；检索要的是「措辞不同但说同一件事」，放低到 0.4。
// 阈值只影响召回宽度，精度由 RRF 融合与名次权重兜底（起点值，待实测校准）。
const fuzzyFloor = 0.4

// fuzzyCandidateCap 是送入 RRF 的模糊候选上限：候选过多会让低相关噪声淹没融合。
const fuzzyCandidateCap = 40

// fuzzySearch 用 MinHash 签名找回「措辞不同但相似」的记忆。
//
// 与 BM25 的差异：BM25 要求词项交集，签名估计字符 3-gram 的 Jaccard——
// 插字、删字、改序仍保留相当比例的 3-gram，而 bigram 精确匹配会失败。
// 候选按相似度降序返回（Rank 字段暂存相似度），供 fuseRecall 只按名次融合。
func (s *Store) fuzzySearch(q SearchQuery, now int64) ([]Hit, error) {
	parts, filterArgs := searchWhereParts(q, now)
	rows, err := s.db.Query(
		`SELECT m.id, m.content, m.kind, m.project, m.salience, m.updated_at, ms.sig,
		        `+DecaySQLExprFor("m.", now)+` AS decayed
		   FROM mem_sigs ms
		   JOIN memories m ON m.id = ms.memory_id
		  WHERE `+strings.Join(parts, " AND "), filterArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	qsig := similarity.Sign(q.Query)
	var cands []Hit
	for rows.Next() {
		var h Hit
		var sig []byte
		if err := rows.Scan(&h.ID, &h.Content, &h.Kind, &h.Project, &h.Salience, &h.UpdatedAt, &sig, &h.Decayed); err != nil {
			return nil, err
		}
		if len(sig) == 0 {
			continue
		}
		sim := similarity.Estimate(qsig, decodeSig(sig))
		if sim < fuzzyFloor {
			continue
		}
		h.Rank = sim
		cands = append(cands, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 相似度降序；同分按 id 升序，保证可复现
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Rank != cands[j].Rank {
			return cands[i].Rank > cands[j].Rank
		}
		return cands[i].ID < cands[j].ID
	})
	// 与别的路共用同一个入池上限（limit*factor），各路池子深度才可比
	capN := fuzzyCandidateCap
	if q.Limit > 0 && q.Limit < capN {
		capN = q.Limit
	}
	if len(cands) > capN {
		cands = cands[:capN]
	}
	return cands, nil
}

// rrfK 是 RRF 的分母常数（k + rank）。取 60 是通行做法：对名次差异不敏感，
// 多路都出现的文档显著领先只出现在单路的文档。
const rrfK = 60

// recallPoolFactor 是每路召回池相对最终条数的倍数。各路名次不同源，
// 池子必须比 limit 深才能让「单路靠后、多路重合」的条目进入融合。
const recallPoolFactor = 4

// 召回路名。既是 HitSignals 的归类依据，也让「谁把这条带回来的」可被直接读出。
const (
	streamPrecise = "precise"
	streamBroad   = "broad"
	streamFuzzy   = "fuzzy"
)

// 各召回路权重。依据是**证据强度**，不是调参手感：
//   - precise 要求查询词组内全部 bigram 同时出现（AND），命中即强证据，取 1.0 作基准；
//   - broad 只要求任一词项出现（OR），一条记忆可能仅凭一个常见 bigram 就进候选，
//     单凭它不足以证明相关，故按 0.8 折；
//   - fuzzy 是 MinHash 对 3-gram Jaccard 的**估计**，有采样误差、对短文本尤其敏感，
//     且字面相似不等于语义相关（可能意思相反），权重最低取 0.6。
//
// 这三条把权重的作用域限制在「同层内调次序」：精确命中始终前置（见 fuseRecall），
// 缺席的流不占分母（见 fuseDenominator），所以权重取值不会把精度契约交给调参。
const (
	weightPrecise = 1.0
	weightBroad   = 0.8
	weightFuzzy   = 0.6
)

// recallStream 是一路召回的全部产物：路名、权重、已按名次排好的候选。
type recallStream struct {
	name   string
	weight float64
	hits   []Hit
}

// fuseDenominator 是融合分的归一化分母：只累计**真正产出结果**的流的权重。
//
// 为什么不能固定用三路权重之和（2.4）：若某次查询只有 precise 有结果，固定分母会把
// 每条分数压到 1/2.4，于是「单信号」与「三信号」两次查询的分数量纲不同，
// 任何跨查询复用的阈值（注入门槛、置信度展示）都会失准。只对在场的流归一化，
// 单信号时分数退化为 1/(k+rank)，与未融合的单路检索完全同量纲。
func fuseDenominator(streams []recallStream) float64 {
	var sum float64
	for _, st := range streams {
		if len(st.hits) > 0 {
			sum += st.weight
		}
	}
	return sum
}

// fuseRecall 用「加权 RRF + 自适应分母」融合多路检索结果（Reciprocal Rank Fusion）。
// 只依赖名次不依赖分数，因此 bm25 与 Jaccard 可以同场排序。
//
// 排序主键有两条，顺序不可颠倒：
//  1. 是否被 precise 命中。精确命中是「查询词组整体出现」的强证据，只靠 broad/fuzzy
//     进来的条目一律不得越过它。这一条不能只靠分数：broad+fuzzy 双路第 1 的得分
//     （0.8+0.6）会高于只被 precise 单路命中的第 1 名（1.0），若按分排序就会越位。
//  2. 融合分降序；同分按「出现的路数多者先、先见顺序先」破平，完全确定。
//
// 融合后 Rank 改写为名次（1 起，越小越相关），方向与单路 bm25 一致；
// Score / Signals 只是明细，不改变 Rank 与 Salience 的既有语义。
func fuseRecall(streams []recallStream) []Hit {
	denom := fuseDenominator(streams)
	if denom == 0 {
		return nil
	}
	type entry struct {
		hit     Hit
		signals HitSignals
		exact   bool
		first   int
		seen    int
	}
	idx := make(map[string]*entry, 8)
	var order []*entry
	for _, st := range streams {
		for i, h := range st.hits {
			e, ok := idx[h.ID]
			if !ok {
				// 首次出现的路决定保留哪些原始字段：precise 在前，
				// 其 bm25 名次比后出现的路的名次更能解释排位。
				e = &entry{hit: h, first: len(order)}
				idx[h.ID] = e
				order = append(order, e)
			}
			contrib := st.weight / float64(rrfK+i+1) / denom
			switch st.name {
			case streamPrecise:
				e.signals.Precise += contrib
				e.exact = true
			case streamBroad:
				e.signals.Broad += contrib
			case streamFuzzy:
				e.signals.Fuzzy += contrib
			}
			e.seen++
		}
	}
	for _, e := range order {
		e.hit.Score = e.signals.Precise + e.signals.Broad + e.signals.Fuzzy
		e.hit.Signals = &e.signals
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if a.exact != b.exact {
			return a.exact
		}
		if a.hit.Score != b.hit.Score {
			return a.hit.Score > b.hit.Score
		}
		if a.seen != b.seen {
			return a.seen > b.seen
		}
		// 相关性完全打平时，用 Ebbinghaus 派生分决定先看哪条：常被命中、最近用过的
		// 更可能仍然成立。放在 first 之前，是因为 first 依赖召回顺序（SQL 细节的
		// 副产物），而派生分是可解释的；否则同一个查询在不同库大小下顺序会漂。
		if a.hit.Decayed != b.hit.Decayed {
			return a.hit.Decayed > b.hit.Decayed
		}
		return a.first < b.first
	})
	out := make([]Hit, len(order))
	for i, e := range order {
		e.hit.Rank = float64(i + 1)
		out[i] = e.hit
	}
	return out
}

// ---------- 生命周期：命中反馈 / 淘汰 / 删除 ----------

// resolveID 支持完整 ID 或前缀（CLI 输出的是 8 位短 ID）。
func (s *Store) resolveID(idOrPrefix string) (string, error) {
	idOrPrefix = strings.TrimSpace(idOrPrefix)
	if idOrPrefix == "" {
		return "", errors.New("ID 为空")
	}
	var id string
	err := s.db.QueryRow(`SELECT id FROM memories WHERE id = ?`, idOrPrefix).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	rows, err := s.db.Query(`SELECT id FROM memories WHERE id LIKE ?`, idOrPrefix+"%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var x string
		if err := rows.Scan(&x); err != nil {
			return "", err
		}
		ids = append(ids, x)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("未找到记忆: %s", idOrPrefix)
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("前缀 %q 歧义，匹配到 %d 条，请使用更长的 ID", idOrPrefix, len(ids))
	}
}

// Touch 记录一次命中：刷新 last_seen_at 并累加 access_count（衰减与排序的依据）。
func (s *Store) Touch(idOrPrefix string) (string, error) {
	id, err := s.resolveID(idOrPrefix)
	if err != nil {
		return "", err
	}
	if _, err := s.db.Exec(
		`UPDATE memories SET last_seen_at = ?, access_count = access_count + 1 WHERE id = ?`,
		time.Now().Unix(), id,
	); err != nil {
		return "", err
	}
	return id, nil
}

// Forget 显式删除一条记忆（tags 经外键级联删除）。
func (s *Store) Forget(idOrPrefix string) (string, error) {
	id, err := s.resolveID(idOrPrefix)
	if err != nil {
		return "", err
	}
	if _, err := s.db.Exec(`DELETE FROM memories WHERE id = ?`, id); err != nil {
		return "", err
	}
	return id, nil
}

// GCResult 描述一次回收的结果。
type GCResult struct {
	Expired int `json:"expired"` // 硬过期（TTL 到期）
	Decayed int `json:"decayed"` // 久未命中且重要性低
	Kept    int `json:"kept"`
}

// GC 回收两类记忆：TTL 到期的，以及久未命中且 salience 低于阈值的。
// 高 salience 的记忆即使久未命中也保留——重要性应当能抵御遗忘。
func (s *Store) GC(maxIdle time.Duration, minSalience float64) (*GCResult, error) {
	if maxIdle <= 0 {
		maxIdle = 720 * time.Hour // 默认 30 天
	}
	if minSalience <= 0 {
		minSalience = 0.2
	}
	now := time.Now().Unix()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	res := &GCResult{}

	del := func(where string, args ...any) (int, error) {
		r, err := tx.Exec("DELETE FROM memories WHERE "+where, args...)
		if err != nil {
			return 0, err
		}
		n, err := r.RowsAffected()
		return int(n), err
	}

	expired, err := del(`expires_at IS NOT NULL AND expires_at <= ?`, now)
	if err != nil {
		return nil, err
	}
	// 判据从「静态 salience < 阈值」换成「按 Ebbinghaus 算到此刻的派生分 < 阈值」。
	// 这是一处**显式的语义变化**：重要性从此随时间衰减——一条 salience=0.9 的记忆
	// 若长期不被命中，派生分会跌破门槛而被回收。这正是遗忘曲线的意图，不是副作用。
	// maxIdle 仍然保留为硬门槛：派生分再低，也必须闲置满 maxIdle 才进入候选，
	// 否则刚写入的低声望记忆会在同一次 gc 里被立刻清掉。
	// 下限 floor(0.05) 起作用的前提是它低于 minSalience(默认 0.2)——若调用方把
	// minSalience 调到 floor 之下，回收会退化为「按闲置时间删除」（见 decay.go）。
	cutoff := now - int64(maxIdle.Seconds())
	decayed, err := del(`last_seen_at < ? AND `+DecaySQLExpr(now)+` < ?`, cutoff, minSalience)
	if err != nil {
		return nil, err
	}
	res.Expired, res.Decayed = expired, decayed

	if err := tx.QueryRow(`SELECT COUNT(*) FROM memories`).Scan(&res.Kept); err != nil {
		return nil, err
	}
	return res, tx.Commit()
}

// ---------- 统计 ----------

// Stats 是库的概览信息。
type Stats struct {
	Path        string         `json:"path"`
	SizeBytes   int64          `json:"size_bytes"`
	Total       int            `json:"total"`
	Live        int            `json:"live"`
	Superseded  int            `json:"superseded"`
	ByKind      map[string]int `json:"by_kind"`
	ByProject   map[string]int `json:"by_project"`
	ByActor     map[string]int `json:"by_actor"`
	ExpiredLive int            `json:"expired_pending_gc"`
	ByTable     map[string]int `json:"by_table"`
}

// ClaimHookEvent 原子地声明「本次钩子事件归我处理」。
//
// 语义（单条 SQL 完成，无需显式事务）：
//   - 键不存在          → 插入成功 → 返回 true（归我）
//   - 键存在且 ts 已过期 → 更新成功 → 返回 true（归我）
//   - 键存在且 ts 仍新鲜 → WHERE 不满足、更新 0 行 → 返回 false（别人刚处理过，应抑制）
//
// 为什么必须原子：宿主的合并语义是**并行执行**，两处配置可能同时拉起进程。
// 若先 SELECT 再 INSERT，两个进程都会读到「不存在」而双双注入，去重形同虚设。
//
// staleBefore 由调用方按「窗口」算好：ts 早于它的记录视为过期，允许重新声明。
func (s *Store) ClaimHookEvent(key string, now, staleBefore int64) (bool, error) {
	const stmt = `INSERT INTO hook_dedup(key, ts) VALUES(?, ?)
	              ON CONFLICT(key) DO UPDATE SET ts = excluded.ts
	              WHERE hook_dedup.ts < ?`
	res, err := s.db.Exec(stmt, key, now, staleBefore)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// PruneHookDedup 清掉过期的去重记录（避免表无限增长）。
func (s *Store) PruneHookDedup(before int64) error {
	_, err := s.db.Exec(`DELETE FROM hook_dedup WHERE ts < ?`, before)
	return err
}

// sortedTagKeys 固定标记的遍历顺序，保证同一组标记生成同一条 SQL（可测、可复现）。
func sortedTagKeys(tags map[string]string) []string {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ContentsByRefs 批量取内容，供审计回溯把「这条记录涉及哪些记忆」还原成可读文本。
//
// 同时按 id 与 content_hash 匹配，返回的 map **两种键都填**：
// 读侧记录存的是本地 id，写侧记录存的是 content_hash（跨设备可连接），
// 调用方不必关心是哪种。
// 找不到的引用不报错（记忆可能已被删除 / 被取代），调用方按缺省处理。
func (s *Store) ContentsByRefs(refs []string) (map[string]string, error) {
	out := make(map[string]string, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	const batch = 200
	for i := 0; i < len(refs); i += batch {
		end := i + batch
		if end > len(refs) {
			end = len(refs)
		}
		chunk := refs[i:end]
		ph := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)*2)
		for j, r := range chunk {
			ph[j] = "?"
			args = append(args, r)
		}
		for _, r := range chunk {
			args = append(args, r)
		}
		rows, err := s.db.Query(
			`SELECT id, content_hash, content FROM memories
			  WHERE id IN (`+strings.Join(ph, ",")+`) OR content_hash IN (`+strings.Join(ph, ",")+`)`,
			args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, hash, content string
			if err := rows.Scan(&id, &hash, &content); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = content
			out[hash] = content
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// HashByID 取一条记忆的 content_hash。
// 评测的金标准用哈希表达目标，因此需要按 id 反查哈希。
func (s *Store) HashByID(id string) (string, error) {
	var h string
	err := s.db.QueryRow(`SELECT content_hash FROM memories WHERE id = ?`, id).Scan(&h)
	return h, err
}

// visibilityWhere 返回「一条记忆是否对检索可见」的条件。
//
// Search 与 List 必须共用同一份判据：两处各写一遍迟早会漂移，
// 而漂移的表现是「搜得到但列不出」或反之，极难察觉。
func visibilityWhere() []string {
	return []string{
		"(m.expires_at IS NULL OR m.expires_at > ?)",
		// 已被相似归并取代的记忆不再出现：否则用户会同时看到两条互相矛盾的答案。
		// 它们仍留在库里（可由 export 带走、可追溯），只是不参与检索。
		"m.superseded_by IS NULL",
		// 人工撤回（docs/design-data-lifecycle.md §6.4）：立即退出主检索，但**不复用**
		// superseded_by——那是「被新版本取代」，与「这条是错的」是两件事，混用会让
		// 撤回变成不可逆的归并，恢复时找不到原状态。
		"m.review_state <> 'withdrawn'",
	}
}

// ListQuery 是「不依赖全文检索」的列举条件。
//
// 与 SearchQuery 的分工：Search 要匹配词，List 只要「最重要 / 最近的」。
// 会话起始注入需要的是后者 —— 那时还没有用户提问，没有关键词可用。
type ListQuery struct {
	Scope string // "current" = 本工程 + 全局；"project" = 只本工程（供钩子分段注入去重）；
	// "global" = 只要全局；"all" = 显式跨工程（忽略 Project）；"" = Project 非空则按其过滤
	Project string
	Kind    string            // 限定类型，"all"/空 表示不限
	Tags    map[string]string // 限定标记，AND 语义
	Limit   int
}

// List 按重要性降序列出可见记忆（同 salience 时取最近命中的在前）。
func (s *Store) List(q ListQuery) ([]Hit, error) {
	if q.Limit <= 0 {
		q.Limit = 10
	}
	args := []any{time.Now().Unix()}
	where := visibilityWhere()

	switch q.Scope {
	case "current":
		where = append(where, "(m.project = ? OR m.project = '')")
		args = append(args, q.Project)
	case "project":
		// 只取本工程，不含全局 —— 供「硬规则」与「本工程记忆」分段注入时去重
		where = append(where, "m.project = ?")
		args = append(args, q.Project)
	case "global":
		where = append(where, "m.project = ''")
	case "all":
		// 显式跨工程：忽略 Project。
		// CLI 侧把「--scope all + --project」判为矛盾用法，免得用户以为过滤生效了。
	case "":
		// 未指定作用域：Project 非空即按它过滤（与 Search 的 default 分支同义）
		if q.Project != "" {
			where = append(where, "m.project = ?")
			args = append(args, q.Project)
		}
	}
	if q.Kind != "" && q.Kind != "all" {
		where = append(where, "m.kind = ?")
		args = append(args, q.Kind)
	}
	// 标记按 AND 语义逐个加 EXISTS，与 Search 的写法保持一致
	for _, k := range sortedTagKeys(q.Tags) {
		where = append(where, "EXISTS (SELECT 1 FROM tags WHERE memory_id = m.id AND key = ? AND value = ?)")
		args = append(args, k, q.Tags[k])
	}
	args = append(args, q.Limit)

	rows, err := s.db.Query(
		`SELECT m.id, m.content, m.kind, m.project, m.salience, m.updated_at, 0.0 AS rank
		   FROM memories m
		  WHERE `+strings.Join(where, " AND ")+`
		  ORDER BY m.salience DESC, m.last_seen_at DESC, m.updated_at DESC, m.id ASC
		  LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.ID, &h.Content, &h.Kind, &h.Project, &h.Salience, &h.UpdatedAt, &h.Rank); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// statsOperationalTables 是不计入「数据条数」的表：它们是索引、去重痕迹、
// 版本戳等运维副产物，随主表行数变化，计进去会把 Total 放大成重复计数。
// 用白名单而非黑名单枚举数据表，避免以后加影子表时又被算进来。
var statsDataTables = []string{
	"memories", "observations", "candidates", "distill_runs",
	"read_traces", "read_trace_items", "tags", "edges", "mem_sigs",
	"evidence_sources", "evidence_archives", "evidence_bundles", "evidence_bundle_items",
	"candidate_evidence", "commit_decisions", "memory_evidence",
}

func (s *Store) Stats() (*Stats, error) {
	st := &Stats{
		Path: s.path, ByKind: map[string]int{}, ByProject: map[string]int{},
		ByActor: map[string]int{}, ByTable: map[string]int{},
	}

	if fi, err := os.Stat(s.path); err == nil {
		st.SizeBytes = fi.Size()
	}
	// Total 是全库口径：各数据表行数之和。旧版只数 memories，导致有观测/候选
	// 却显示「总条数 0」，与 8MB 的库体积自相矛盾。memories 的检索可见性
	// （Live/Superseded/ByKind/ByProject/ExpiredLive）保留独立字段，供检索侧使用。
	for _, table := range statsDataTables {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			return nil, err
		}
		if n > 0 {
			st.ByTable[table] = n
			st.Total += n
		}
	}
	// Live 与 Superseded 是检索可见性的口径：只有 superseded_by IS NULL
	// 且未过期的条目会出现在 search 结果里。
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM memories WHERE superseded_by IS NULL`,
	).Scan(&st.Live); err != nil {
		return nil, err
	}
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM memories WHERE superseded_by IS NOT NULL`,
	).Scan(&st.Superseded); err != nil {
		return nil, err
	}
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM memories WHERE expires_at IS NOT NULL AND expires_at <= ?`,
		time.Now().Unix(),
	).Scan(&st.ExpiredLive); err != nil {
		return nil, err
	}

	if rows, err := s.db.Query(`SELECT kind, COUNT(*) FROM memories GROUP BY kind`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var k string
			var n int
			if err := rows.Scan(&k, &n); err == nil {
				st.ByKind[k] = n
			}
		}
	}
	if rows, err := s.db.Query(`SELECT project, COUNT(*) FROM memories GROUP BY project`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var p string
			var n int
			if err := rows.Scan(&p, &n); err == nil {
				if p == "" {
					p = "(global)"
				}
				st.ByProject[p] = n
			}
		}
	}
	// by_actor 是 commit_decisions 的裁决来源分布，供 12h 巡检算自动化率。
	// 与 ByKind/ByProject 同风格：空表保留空 map（JSON 输出 {} 而非 null）。
	if rows, err := s.db.Query(`SELECT actor, COUNT(*) FROM commit_decisions GROUP BY actor`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var actor string
			var n int
			if err := rows.Scan(&actor, &n); err == nil {
				st.ByActor[actor] = n
			}
		}
	}
	return st, nil
}

// ---------- 资产联动：按源文件反查 ----------

// AssetHit 是「按源文件反查」的一条结果。
//
// 不复用 Hit：Hit 带 Rank/Score/Decayed 这些**检索排序**语义，而按文件反查
// 的排序依据是「工程 → 锚点行 → 创建时间」，填进去只会误导调用方。
type AssetHit struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	Content   string  `json:"content"`
	Project   string  `json:"project"`
	Line      int     `json:"line,omitempty"`    // 0 = provenance 未记录行号
	Preview   string  `json:"preview,omitempty"` // provenance 里的源片段预览
	Salience  float64 `json:"salience"`
	CreatedAt int64   `json:"created_at"`
}

// assetFileExpr / assetLineExpr / assetPreviewExpr 是读 provenance 的三处唯一入口。
//
// 为什么每一处都套 json_valid：SQLite 的 json_extract 遇到**非法 JSON 会直接抛错**
// （malformed JSON），不是返回 NULL。asset 是「看一眼有什么」的查询，一条历史脏数据
// （比如写入中断留下的半截 JSON）不该让整次查询失败。
//
// 目前 WHERE 里的 assetFileExpr 已经会给脏行返回 NULL，从而把它们挡在 SELECT 之前；
// 但那是**执行顺序的巧合**，不是契约：哪天 WHERE 换成前缀匹配或有人复用这几个表达式
// 拼别的语句，没守卫的那个就会成为第一个炸点。三个表达式统一守卫，成本是零。
//
// NULL 与空串的 provenance 同样得到 NULL：json_valid(NULL) = 0，因此这里**有意依赖**
// `= ?` / `IN (...)` 对 NULL 不成立，无需额外加 `provenance IS NOT NULL` 条件。
const (
	assetFileExpr    = `(CASE WHEN json_valid(m.provenance) THEN json_extract(m.provenance, '$.file') END)`
	assetLineExpr    = `(CASE WHEN json_valid(m.provenance) THEN json_extract(m.provenance, '$.line') END)`
	assetPreviewExpr = `COALESCE(CASE WHEN json_valid(m.provenance) THEN json_extract(m.provenance, '$.preview') END, '')`
)

// assetDefaultLimit / assetMaxLimit 约束返回条数：默认够一次代码走读，上限防呆。
const (
	assetDefaultLimit = 50
	assetMaxLimit     = 200
)

// AssetsByFile 查出 provenance.file 命中给定路径字面量集合的记忆。
//
// files 是**一组**候选字面量（同一个文件在库里的不同存法：相对工程根、
// 用户输入的原样、绝对路径），归一化的职责在 CLI 侧，store 只做字面匹配。
//
// 可见性复用 visibilityWhere：按文件反查与 mem search 必须同一口径，
// 否则会出现「搜得到但 asset 查不到」（被归并取代或已过期的记忆两处表现不一致）。
//
// 性能取舍：provenance 没有索引，json_extract 是全表扫描。本地库量级（千级）
// 下毫秒级可接受，且 asset 是按需命令、不在 hook 热路径上。这里**刻意不加**
// 生成列或表达式索引——那是 schema 变更，属于迁移任务的范围，不该由一条
// 查询命令顺带引入。
//
// 排序：project → 锚点行 → created_at DESC。同一文件的多条记忆按行号读起来
// 就是一次代码走读。行号**缺失**（`$.line` 不存在 → json_extract 返回 NULL，
// 不是 0；只有显式写了 `"line": 0` 才是 0）的排在最前：SQLite 升序里 NULL 在前，
// 这符合「没有锚点定位、只有文件级结论」应先被看到的直觉。
func (s *Store) AssetsByFile(files []string, project string, limit int) ([]AssetHit, error) {
	if limit <= 0 {
		limit = assetDefaultLimit
	}
	if limit > assetMaxLimit {
		limit = assetMaxLimit
	}
	// 去重既省占位符也避免 IN 列表里重复值（对结果无影响，但让 SQL 可读）。
	seen := make(map[string]bool, len(files))
	uniq := make([]string, 0, len(files))
	for _, f := range files {
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		uniq = append(uniq, f)
	}
	if len(uniq) == 0 {
		return nil, nil
	}

	where := visibilityWhere()
	args := []any{time.Now().Unix()}
	if project != "" {
		where = append(where, "m.project = ?")
		args = append(args, project)
	}
	ph := make([]string, len(uniq))
	for i, f := range uniq {
		ph[i] = "?"
		args = append(args, f)
	}
	where = append(where, assetFileExpr+" IN ("+strings.Join(ph, ",")+")")
	args = append(args, limit)

	rows, err := s.db.Query(
		`SELECT m.id, m.kind, m.content, m.project, `+assetLineExpr+`,
		        `+assetPreviewExpr+`,
		        m.salience, m.created_at
		   FROM memories m
		  WHERE `+strings.Join(where, " AND ")+`
		  ORDER BY m.project, `+assetLineExpr+`, m.created_at DESC
		  LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AssetHit
	for rows.Next() {
		var h AssetHit
		var line sql.NullInt64
		if err := rows.Scan(&h.ID, &h.Kind, &h.Content, &h.Project, &line,
			&h.Preview, &h.Salience, &h.CreatedAt); err != nil {
			return nil, err
		}
		if line.Valid {
			h.Line = int(line.Int64)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
