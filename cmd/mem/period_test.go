package main

// 周期标识与区间的纯函数用例（Task 1）。
//
// 口径：ISO 周（本地时区）；跨年必须用 ISO week-year（2027-01-01 属于 2026-W53）；
// 非法周期必须显式报错，不能悄悄规整成隔壁周。

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPeriodIDISOWeekCrossYear(t *testing.T) {
	cases := []struct {
		name string
		at   time.Time
		want string
	}{
		{"2026 第 1 周起点", time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local), "2026-W01"},
		{"2026 第 47 周周日末尾", time.Date(2026, 11, 22, 23, 59, 59, 0, time.Local), "2026-W47"},
		{"2026 第 48 周周一零点", time.Date(2026, 11, 23, 0, 0, 0, 0, time.Local), "2026-W48"},
		{"2026 第 49 周周一零点", time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local), "2026-W49"},
		{"2021 元旦属于 2020-W53", time.Date(2021, 1, 1, 9, 0, 0, 0, time.Local), "2020-W53"},
		{"2026 年末是第 53 周", time.Date(2026, 12, 31, 9, 0, 0, 0, time.Local), "2026-W53"},
		{"2027 元旦仍属 2026-W53", time.Date(2027, 1, 1, 9, 0, 0, 0, time.Local), "2026-W53"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := periodID(c.at); got != c.want {
				t.Fatalf("periodID(%s) = %q，want %q", c.at.Format(time.RFC3339), got, c.want)
			}
		})
	}

	// 同一时刻用不同时区表示，周期归属必须一致（先换本地时区再取 ISOWeek）。
	local := time.Date(2026, 11, 30, 0, 30, 0, 0, time.Local)
	if got, want := periodID(local.In(time.UTC)), periodID(local); got != want {
		t.Fatalf("时区不应改变周期归属：UTC=%q local=%q", got, want)
	}
}

func TestPeriodRange(t *testing.T) {
	cases := []struct {
		period                 string
		startY, startM, startD int
		endY, endM, endD       int
	}{
		{"2026-W48", 2026, 11, 23, 2026, 11, 30},
		{"2026-W53", 2026, 12, 28, 2027, 1, 4},
		{"2020-W53", 2020, 12, 28, 2021, 1, 4},
	}
	for _, c := range cases {
		t.Run(c.period, func(t *testing.T) {
			start, end, err := periodRange(c.period)
			if err != nil {
				t.Fatalf("periodRange(%q): %v", c.period, err)
			}
			wantStart := time.Date(c.startY, time.Month(c.startM), c.startD, 0, 0, 0, 0, time.Local)
			wantEnd := time.Date(c.endY, time.Month(c.endM), c.endD, 0, 0, 0, 0, time.Local)
			if !start.Equal(wantStart) || !end.Equal(wantEnd) {
				t.Fatalf("periodRange(%q) = [%s, %s)，want [%s, %s)",
					c.period, start, end, wantStart, wantEnd)
			}
			if got := periodID(start); got != c.period {
				t.Fatalf("区间起点回代 periodID = %q，want %q", got, c.period)
			}
			if d := end.Sub(start); d != 7*24*time.Hour {
				t.Fatalf("区间长度应为 7 天，got %s", d)
			}
		})
	}
}

func TestPeriodRangeRejectsInvalid(t *testing.T) {
	for _, period := range []string{
		"", "2026-W4", "2026W48", "2026-W00", "2026-W54",
		"2021-W53", "abcd-W01", "2026-W1x", "2026-48",
	} {
		if _, _, err := periodRange(period); err == nil {
			t.Errorf("periodRange(%q) 应报错", period)
		}
	}
}

func TestPeriodPathsAndRetentionConstants(t *testing.T) {
	if TransientRetention != 7*24*time.Hour {
		t.Fatalf("TransientRetention = %s，want 7d", TransientRetention)
	}
	if MetricsRetention != 8 || SamplesRetention != 4 {
		t.Fatalf("保留周期数 = %d/%d，want 8/4", MetricsRetention, SamplesRetention)
	}
	dbPath := filepath.Join("tmp", "v2mem", "mem.db")
	if got, want := periodsDir(dbPath), filepath.Join("tmp", "v2mem", "periods"); got != want {
		t.Fatalf("periodsDir = %q，want %q", got, want)
	}
	if got := periodMetricsPath(dbPath, "2026-W48"); !strings.HasSuffix(got, "periods/2026-W48.metrics.md") {
		t.Fatalf("指标文件路径异常: %q", got)
	}
	if got := periodSamplesPath(dbPath, "2026-W48"); !strings.HasSuffix(got, "periods/2026-W48.samples.md") {
		t.Fatalf("样本文件路径异常: %q", got)
	}
}
