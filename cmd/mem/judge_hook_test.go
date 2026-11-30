package main

// 积压触发是自动链路里最容易失控的一处：判定跑多了就烧钱，跑少了候选会在 7 天保留期内被清掉。
// 所以两条判据（年龄门、冷却）都单独测；开关三态（缺省开 / 显式关 / env 覆盖）也要分别钉住。

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/harness"
	"github.com/v2camp/v2mem/internal/store"
)

func TestShouldSpawnJudge(t *testing.T) {
	const day = 24 * time.Hour
	now := int64(1_700_000_000)
	cases := []struct {
		name      string
		oldestAge int64
		last      int64
		want      bool
	}{
		{"最老 25h 且从未跑过", 25 * 3600, 0, true},
		{"最老 23h 未到年龄门", 23 * 3600, 0, false},
		{"年龄够但在冷却内", 25 * 3600, now - 3600, false},
		{"年龄够且过冷却", 25 * 3600, now - int64(day.Seconds()), true},
		{"没有未判定 pending", 0, 0, false},
		{"没有 pending 时即便过了冷却也不发", 0, now - int64(day.Seconds())*7, false},
	}
	for _, c := range cases {
		if got := shouldSpawnJudge(c.oldestAge, c.last, now, day, day); got != c.want {
			t.Errorf("%s: shouldSpawnJudge(%d, %d) = %v, want %v", c.name, c.oldestAge, c.last, got, c.want)
		}
	}
}

// 触发年龄可由 MEM_JUDGE_TRIGGER_AGE 覆盖；非法、非正值一律回默认，
// 免得一次手误把自动判定变成每轮都跑。
func TestJudgeTriggerAge(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want time.Duration
	}{
		{"缺省", "", judgeDefaultTriggerAge},
		{"合法覆盖", "6h", 6 * time.Hour},
		{"非法值回默认", "不是时长", judgeDefaultTriggerAge},
		{"零值回默认", "0s", judgeDefaultTriggerAge},
		{"负值回默认", "-1h", judgeDefaultTriggerAge},
	}
	for _, c := range cases {
		t.Setenv("MEM_JUDGE_TRIGGER_AGE", c.env)
		if got := judgeTriggerAge(); got != c.want {
			t.Errorf("%s: judgeTriggerAge() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestJudgeStateRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "judge-state.json")
	if got := readJudgeState(p); got != 0 {
		t.Fatalf("缺失文件应返回 0，got %d", got)
	}
	if err := writeJudgeState(p, 12345); err != nil {
		t.Fatalf("writeJudgeState: %v", err)
	}
	if got := readJudgeState(p); got != 12345 {
		t.Fatalf("应读回 12345，got %d", got)
	}
}

// seedPending 造 n 条未判定 pending，并把 created_at 拨到 25h 前：
// 触发口径是「最老 pending 年龄 ≥ 1 天」，刚插入的候选再多也不该触发。
func seedPending(t *testing.T, st *store.Store, n int) {
	t.Helper()
	seedPendingAt(t, st, n, time.Now().Add(-25*time.Hour).Unix())
}

// seedPendingAt 造 n 条指定 created_at 的未判定 pending。
func seedPendingAt(t *testing.T, st *store.Store, n int, createdAt int64) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := st.InsertCandidate(store.CandidateInput{
			SessionID: "s-trigger", Project: "v2mem", Kind: "decision",
			Content: "触发器测试候选 " + time.Now().Format("150405.000000000") + string(rune('a'+i%26)),
			Source:  "distill",
		}); err != nil {
			t.Fatalf("InsertCandidate: %v", err)
		}
	}
	if _, err := st.DB().Exec(
		`UPDATE candidates SET created_at = ? WHERE session_id = ?`, createdAt, "s-trigger"); err != nil {
		t.Fatalf("回拨 created_at: %v", err)
	}
}

// 没有任何可用模型配置（没有 model.json / 配了也跑不了）时不拉起：没有模型就无从判定。
func TestMaybeSpawnJudgeOffByDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEM_JUDGE_SPAWN", "")
	db := filepath.Join(t.TempDir(), "mem.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	seedPending(t, st, 25)
	st.Close()

	called := 0
	startJudgeProc = func(string, int) error { called++; return nil }
	t.Cleanup(func() { startJudgeProc = defaultStartJudge })

	maybeSpawnJudge(db, harness.EventStop)
	if called != 0 {
		t.Fatalf("未开 MEM_JUDGE_SPAWN 时不应拉起判定，called=%d", called)
	}
}

// 开了之后：年龄门满足发一次，冷却内不发第二次；拉起参数里不得有任何改库开关。
func TestMaybeSpawnJudgeFiresOncePerCooldown(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEM_JUDGE_SPAWN", "1")
	t.Setenv("MEM_JUDGE_MIN_PENDING", "20")
	db := filepath.Join(t.TempDir(), "mem.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	seedPending(t, st, 21)
	st.Close()

	var calls int
	var gotLimit int
	startJudgeProc = func(_ string, limit int) error {
		calls++
		gotLimit = limit
		return nil
	}
	t.Cleanup(func() { startJudgeProc = defaultStartJudge })

	maybeSpawnJudge(db, harness.EventStop)
	maybeSpawnJudge(db, harness.EventStop) // 冷却内第二次
	if calls != 1 {
		t.Fatalf("冷却内应只发一次，calls=%d", calls)
	}
	if gotLimit != 20 {
		t.Errorf("应以单批上限拉起，got limit=%d", gotLimit)
	}
}

// 低量工程：只有 2 条未判定 pending，但最老已经 25h，就该拉起——
// 旧口径要等 20 条，这类工程在 7 天保留期内永远等不到。
func TestMaybeSpawnJudgeFiresOnOldestAgeWithFewPending(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEM_JUDGE_SPAWN", "1")
	db := filepath.Join(t.TempDir(), "mem.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	seedPending(t, st, 2)
	st.Close()

	called := 0
	startJudgeProc = func(string, int) error { called++; return nil }
	t.Cleanup(func() { startJudgeProc = defaultStartJudge })

	maybeSpawnJudge(db, harness.EventStop)
	if called != 1 {
		t.Fatalf("最老 pending 满 1 天就应拉起，called=%d", called)
	}
}

// 年龄门优先于条数：只要最老的还不够老，候选再多也不提前触发；
// 旧口径的「20 条」不再单独构成触发条件。
func TestMaybeSpawnJudgeIgnoresCountAlone(t *testing.T) {
	cases := []struct {
		name string
		n    int
		age  time.Duration
	}{
		{"20 条但都是新的", 20, time.Minute},
		{"100 条但最老 23h", 100, 23 * time.Hour},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("MEM_JUDGE_SPAWN", "1")
			db := filepath.Join(t.TempDir(), "mem.db")
			st, err := store.Open(db)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			seedPendingAt(t, st, c.n, time.Now().Add(-c.age).Unix())
			st.Close()

			called := 0
			startJudgeProc = func(string, int) error { called++; return nil }
			t.Cleanup(func() { startJudgeProc = defaultStartJudge })

			maybeSpawnJudge(db, harness.EventStop)
			if called != 0 {
				t.Fatalf("未到年龄门不应拉起，called=%d", called)
			}
		})
	}
}

// 空库不拉起：没有未判定 pending 时年龄为 0，不该白烧一次模型调用。
func TestMaybeSpawnJudgeNoPending(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEM_JUDGE_SPAWN", "1")
	db := filepath.Join(t.TempDir(), "mem.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	st.Close()

	called := 0
	startJudgeProc = func(string, int) error { called++; return nil }
	t.Cleanup(func() { startJudgeProc = defaultStartJudge })

	maybeSpawnJudge(db, harness.EventStop)
	if called != 0 {
		t.Fatalf("无 pending 不应拉起，called=%d", called)
	}
}

// 读路径事件不得触发：判定走网络，绝不能挂在 PromptSubmit 上。
func TestMaybeSpawnJudgeSkipsReadEvents(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEM_JUDGE_SPAWN", "1")
	db := filepath.Join(t.TempDir(), "mem.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	seedPending(t, st, 25)
	st.Close()

	called := 0
	startJudgeProc = func(string, int) error { called++; return nil }
	t.Cleanup(func() { startJudgeProc = defaultStartJudge })

	maybeSpawnJudge(db, harness.EventPromptSubmit)
	maybeSpawnJudge(db, harness.EventSessionStart)
	if called != 0 {
		t.Fatalf("读路径事件不应触发判定，called=%d", called)
	}
}

// 用临时 HOME 写一个开了 auto_spawn 的 model.json —— 钩子读的是文件，不是用户的 shell。
func setupAutoSpawnHome(t *testing.T, cfg distill.ModelConfig) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	p := filepath.Join(home, ".v2mem", "model.json")
	if err := distill.SaveModelConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	return p
}

func seedPendingAndSpy(t *testing.T) (*int, string) {
	t.Helper()
	db := filepath.Join(t.TempDir(), "mem.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	seedPending(t, st, 25)
	st.Close()

	called := new(int)
	startJudgeProc = func(string, int) error { *called++; return nil }
	t.Cleanup(func() { startJudgeProc = defaultStartJudge })
	return called, db
}

// setup 配好模型后写进 model.json 的 auto_spawn，应让钩子在没有环境变量时也拉起判定。
func TestMaybeSpawnJudgeFromModelConfig(t *testing.T) {
	setupAutoSpawnHome(t, distill.ModelConfig{Mode: "cli", CLI: "codebuddy", ModelTag: "codebuddy@1+tpl2", AutoSpawn: distill.BoolPtr(true)})
	t.Setenv("MEM_JUDGE_SPAWN", "")
	called, db := seedPendingAndSpy(t)

	maybeSpawnJudge(db, harness.EventStop)
	if *called != 1 {
		t.Fatalf("model.json 开了 auto_spawn 应拉起一次，called=%d", *called)
	}
}

// 缺省（老配置没有 auto_spawn 字段）：有可用模型即开，升级后不再需要重跑 mem setup。
func TestMaybeSpawnJudgeDefaultsOnWithModelConfig(t *testing.T) {
	setupAutoSpawnHome(t, distill.ModelConfig{Mode: "cli", CLI: "codebuddy", ModelTag: "codebuddy@1+tpl2"})
	t.Setenv("MEM_JUDGE_SPAWN", "")
	called, db := seedPendingAndSpy(t)

	maybeSpawnJudge(db, harness.EventStop)
	if *called != 1 {
		t.Fatalf("auto_spawn 缺省且有模型配置时应拉起一次，called=%d", *called)
	}
}

// 显式 false 是用户的拒绝：与「缺省」必须可区分，不能因为默认开就拉起。
func TestMaybeSpawnJudgeExplicitFalseVetoes(t *testing.T) {
	setupAutoSpawnHome(t, distill.ModelConfig{Mode: "cli", CLI: "codebuddy", ModelTag: "codebuddy@1+tpl2", AutoSpawn: distill.BoolPtr(false)})
	t.Setenv("MEM_JUDGE_SPAWN", "")
	called, db := seedPendingAndSpy(t)

	maybeSpawnJudge(db, harness.EventStop)
	if *called != 0 {
		t.Fatalf("显式 auto_spawn=false 不应拉起判定，called=%d", *called)
	}
}

// MEM_JUDGE_SPAWN=1 仍是最优先的强制开：脚本/CI 可以无视文件里的关闭。
func TestMaybeSpawnJudgeEnvOneOverridesExplicitFalse(t *testing.T) {
	setupAutoSpawnHome(t, distill.ModelConfig{Mode: "cli", CLI: "codebuddy", ModelTag: "codebuddy@1+tpl2", AutoSpawn: distill.BoolPtr(false)})
	t.Setenv("MEM_JUDGE_SPAWN", "1")
	called, db := seedPendingAndSpy(t)

	maybeSpawnJudge(db, harness.EventStop)
	if *called != 1 {
		t.Fatalf("MEM_JUDGE_SPAWN=1 应压过显式 false，called=%d", *called)
	}
}

// 显式 0 是总闸：即使配置文件开了也要能一键关掉（GUI 宿主没法 export，这是主要关闭方式之一）。
func TestMaybeSpawnJudgeEnvZeroVetoesConfig(t *testing.T) {
	setupAutoSpawnHome(t, distill.ModelConfig{Mode: "cli", CLI: "codebuddy", ModelTag: "codebuddy@1+tpl2", AutoSpawn: distill.BoolPtr(true)})
	t.Setenv("MEM_JUDGE_SPAWN", "0")
	called, db := seedPendingAndSpy(t)

	maybeSpawnJudge(db, harness.EventStop)
	if *called != 0 {
		t.Fatalf("MEM_JUDGE_SPAWN=0 应压过配置里的 auto_spawn，called=%d", *called)
	}
}

// mode=off 时即使残留 auto_spawn=true 也不得拉起：关掉模型来源就该停止一切外发。
func TestMaybeSpawnJudgeOffModeVetoesConfig(t *testing.T) {
	setupAutoSpawnHome(t, distill.ModelConfig{Mode: "off", AutoSpawn: distill.BoolPtr(true)})
	t.Setenv("MEM_JUDGE_SPAWN", "")
	called, db := seedPendingAndSpy(t)

	maybeSpawnJudge(db, harness.EventStop)
	if *called != 0 {
		t.Fatalf("mode=off 不应拉起判定，called=%d", *called)
	}
}

// 配置里的 auto_spawn 不得成为读路径的额外 I/O：读路径在读文件之前就返回。
func TestMaybeSpawnJudgeConfigDoesNotTouchReadPath(t *testing.T) {
	p := setupAutoSpawnHome(t, distill.ModelConfig{Mode: "cli", CLI: "codebuddy", ModelTag: "codebuddy@1+tpl2", AutoSpawn: distill.BoolPtr(true)})
	t.Setenv("MEM_JUDGE_SPAWN", "")
	called, db := seedPendingAndSpy(t)

	// 删掉配置后读路径仍必须零触发（它根本不该去读这个文件）。
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	maybeSpawnJudge(db, harness.EventPromptSubmit)
	if *called != 0 {
		t.Fatalf("读路径不应拉起判定，called=%d", *called)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("读路径不应尝试创建/读取 model.json，stat err=%v", err)
	}
}

// 自动拉起的参数必须显式带落库开关：手动 judge 仍默认影子，自动侧由这里决定。
func TestJudgeArgsCarryApplyFlags(t *testing.T) {
	if got := strings.Join(judgeArgs(20), " "); got != "judge --limit 20 --apply-reject --apply-accept" {
		t.Fatalf("自动拉起参数异常: %q", got)
	}
}

// 旧的 MEM_JUDGE_APPLY 残留只警告、不生效：用户不能以为它还在自动改库。
func TestMaybeSpawnJudgeWarnsDeprecatedApply(t *testing.T) {
	setupAutoSpawnHome(t, distill.ModelConfig{Mode: "cli", CLI: "codebuddy", ModelTag: "codebuddy@1+tpl2", AutoSpawn: distill.BoolPtr(true)})
	t.Setenv("MEM_JUDGE_SPAWN", "")
	t.Setenv("MEM_JUDGE_APPLY", "1")
	called, db := seedPendingAndSpy(t)

	stderr := captureStderr(t, func() { maybeSpawnJudge(db, harness.EventStop) })
	if *called != 1 {
		t.Fatalf("应照常拉起一次，called=%d", *called)
	}
	if !strings.Contains(stderr, "已废弃") {
		t.Fatalf("旧环境变量应给出废弃警告，got %q", stderr)
	}
}

// 拉起失败不得写冷却：fork/exec 偶发失败（临时资源、被系统拦一次）如果也占掉
// 24h 窗口，积压就会整整一天无人处理。这里断言「状态未写 + 下次仍会尝试」。
func TestMaybeSpawnJudgeKeepsCooldownOnSpawnFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MEM_JUDGE_SPAWN", "1")
	t.Setenv("MEM_JUDGE_MIN_PENDING", "20")
	db := filepath.Join(t.TempDir(), "mem.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	seedPending(t, st, 25)
	st.Close()

	calls := 0
	startJudgeProc = func(string, int) error { calls++; return errors.New("fork: resource temporarily unavailable") }
	t.Cleanup(func() { startJudgeProc = defaultStartJudge })

	stderr := captureStderr(t, func() { maybeSpawnJudge(db, harness.EventStop) })
	if calls != 1 {
		t.Fatalf("应尝试拉起一次，calls=%d", calls)
	}
	if !strings.Contains(stderr, "拉起 judge 失败") {
		t.Fatalf("失败应记 stderr，got %q", stderr)
	}
	statePath := filepath.Join(home, ".v2mem", judgeStateFile)
	if got := readJudgeState(statePath); got != 0 {
		t.Fatalf("拉起失败不应写冷却，state ts=%d", got)
	}
	// 关键断言：下一轮没有冷却挡路，仍会再试一次（而不是等 24h）。
	maybeSpawnJudge(db, harness.EventStop)
	if calls != 2 {
		t.Fatalf("失败后下一轮应重试，calls=%d", calls)
	}
}

// 拉起成功后写冷却：否则一个会话的几十次 Stop 会反复拉起判定。
func TestMaybeSpawnJudgeWritesCooldownOnSuccess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MEM_JUDGE_SPAWN", "1")
	t.Setenv("MEM_JUDGE_MIN_PENDING", "20")
	called, db := seedPendingAndSpy(t)

	maybeSpawnJudge(db, harness.EventStop)
	if *called != 1 {
		t.Fatalf("应拉起一次，called=%d", *called)
	}
	if got := readJudgeState(filepath.Join(home, ".v2mem", judgeStateFile)); got <= 0 {
		t.Fatalf("成功后应写冷却，state ts=%d", got)
	}
}

// captureStderr 截获一次调用写到标准错误的内容。
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = old }()
	fn()
	w.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}
