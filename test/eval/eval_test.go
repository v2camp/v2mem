//go:build eval

// 发布评测门禁（新架构）：把 eval/sandbox 的合成记忆写进临时 memory.md，
// 重建派生 SQLite 索引，再用真实检索路径算 Recall@5。
//
// 只读仓库内夹具，不读 ~/.v2mem。口径与 eval-policy.txt 的 recall5_min 对齐：
// 宏平均（每条样本 hit/gold 后取平均），gold 用内容 sha256 前 12 位表达。
package eval

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
)

type seedRow struct {
	Layer   string `json:"layer"`
	Content string `json:"content"`
	Project string `json:"project"`
}

type goldCase struct {
	Query string   `json:"query"`
	Gold  []string `json:"gold"`
	Note  string   `json:"note"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(filepath.Dir(wd))
}

func contentPrefix(content string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(content)))
	return hex.EncodeToString(sum[:])[:12]
}

func readJSONL[T any](t *testing.T, path string) []T {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var row T
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		out = append(out, row)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRecallSandbox(t *testing.T) {
	root := repoRoot(t)
	sandbox := filepath.Join(root, "eval", "sandbox")
	seeds := readJSONL[seedRow](t, filepath.Join(sandbox, "seed.jsonl"))
	cases := readJSONL[goldCase](t, filepath.Join(sandbox, "recall.gold.jsonl"))
	if len(cases) == 0 {
		t.Fatal("recall.gold.jsonl 为空")
	}

	tmp := t.TempDir()
	memoryPath := filepath.Join(tmp, "memory.md")
	indexPath := filepath.Join(tmp, "index", "mem.db")
	var doc memory.Document
	seeded := 0
	for _, row := range seeds {
		// 新管线没有 observation 层：观测类样本不进入已定记忆检索。
		if row.Layer != "" && row.Layer != "memory" {
			continue
		}
		id, err := memory.NewID()
		if err != nil {
			t.Fatal(err)
		}
		project := row.Project
		if project == "" {
			project = "sandbox"
		}
		doc.Entries = append(doc.Entries, memory.Entry{
			ID: id, Project: project, Date: time.Now().Format("2006-01-02"), Content: row.Content,
		})
		seeded++
	}
	if err := memory.WriteAtomic(memoryPath, doc); err != nil {
		t.Fatal(err)
	}
	if err := index.Rebuild(memoryPath, indexPath); err != nil {
		t.Fatal(err)
	}
	idx, err := index.Open(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	var recallSum, strictSum float64
	for _, c := range cases {
		hits, err := idx.Search(c.Query, index.SearchOptions{Project: "sandbox", Scope: "current", Limit: 5})
		if err != nil {
			t.Fatalf("search %q: %v", c.Query, err)
		}
		got := make(map[string]bool, len(hits))
		for _, hit := range hits {
			got[contentPrefix(hit.Content)] = true
		}
		found := 0
		for _, want := range c.Gold {
			if got[strings.ToLower(want)] {
				found++
			}
		}
		if len(c.Gold) > 0 {
			recallSum += float64(found) / float64(len(c.Gold))
		}
		if found == len(c.Gold) {
			strictSum++
		}
	}
	recall := recallSum / float64(len(cases))
	strict := strictSum / float64(len(cases))
	fmt.Printf("recall_at_k=%.4f strict_all_at_k=%.4f cases=%d seeded=%d\n",
		recall, strict, len(cases), seeded)

	limit := policyLimit(t, filepath.Join(root, "eval-policy.txt"))
	if recall < limit {
		t.Fatalf("Recall@5=%.4f 低于 eval-policy.txt 门槛 %.2f", recall, limit)
	}
}

func policyLimit(t *testing.T, path string) float64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("缺少 %s: %v", path, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "recall5_min=") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(line, "recall5_min="))
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			t.Fatalf("recall5_min 不是数字: %q", v)
		}
		return f
	}
	t.Fatal("eval-policy.txt 缺少 recall5_min")
	return 0
}
