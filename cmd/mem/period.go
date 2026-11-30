package main

// 周期产物核心（Task 1）：周期标识、周期区间与保留常量。
//
// 周期默认是 ISO 周（本地时区），标识形如 `2026-W48`。跨年周必须带 ISO
// week-year：2027-01-01 属于 2026-W53，不能写成 2027-W01。
//
// 周期目录取 `<db 所在目录>/periods`，与库同根：`--db` 指到临时库时，
// 周期文件也落临时目录，测试不会碰真实 ~/.v2mem。

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

const (
	// TransientRetention 与 store 侧同一真理源：周期关闭后中间数据的保留期。
	TransientRetention = store.TransientRetention
	// MetricsRetention 保留最近多少个周期的指标文件。
	MetricsRetention = 8
	// SamplesRetention 保留最近多少个周期的样本文件。
	SamplesRetention = 4
)

const (
	periodMetricsSuffix = ".metrics.md"
	periodSamplesSuffix = ".samples.md"
	// periodSampleLimit 是单周期样本上限：超出只计数（溢出数写进文件头），不再落正文。
	periodSampleLimit = 200
	// periodClosedMetaPrefix 是周期关闭标记的 db_meta 键前缀，完整键为
	// `period_closed:<period>`。它只在指标与样本都写成功后才写，失败留空。
	periodClosedMetaPrefix = "period_closed:"
	// periodDisposedMetaPrefix 是「该周期已写入处置清单」的标记。
	// 处置清单只在产生新处置时更新；标记用于报告 already_disposed。
	periodDisposedMetaPrefix = "period_disposed:"
	// periodDisposalMetaPrefix 保存该周期的累计处置 JSON（跨多轮 close 累加，不一刀切清零）。
	periodDisposalMetaPrefix = "period_disposal:"
)

// periodClosedMetaKey 返回某周期的关闭标记键。
func periodClosedMetaKey(period string) string {
	return periodClosedMetaPrefix + period
}

// periodDisposedMetaKey 返回某周期的处置完成标记键。
func periodDisposedMetaKey(period string) string {
	return periodDisposedMetaPrefix + period
}

// periodDisposalMetaKey 返回某周期累计处置 JSON 的存储键。
func periodDisposalMetaKey(period string) string {
	return periodDisposalMetaPrefix + period
}

// periodID 返回 t 所在 ISO 周的标识（本地时区）。
//
// 先换到本地时区再取 ISOWeek：同一时刻用 UTC 表示时 week-year 可能不同，
// 周期归属必须只由「本机日历」决定，调用方传什么 zone 都不影响结果。
func periodID(t time.Time) string {
	t = t.In(time.Local)
	year, week := t.ISOWeek()
	return fmt.Sprintf("%04d-W%02d", year, week)
}

// parsePeriodID 严格解析 `YYYY-Www`。宽进会让 "2026-W4"、"2026W04" 这类
// 半截写法悄悄变成合法标识，周目录名随即分裂成两套。
func parsePeriodID(period string) (year, week int, err error) {
	s := strings.TrimSpace(period)
	if len(s) != 8 || s[4] != '-' || s[5] != 'W' {
		return 0, 0, fmt.Errorf("非法周期 %q：格式应为 YYYY-Www（如 2026-W48）", period)
	}
	year, err = strconv.Atoi(s[:4])
	if err != nil || year < 1 {
		return 0, 0, fmt.Errorf("非法周期 %q：年份无效", period)
	}
	week, err = strconv.Atoi(s[6:])
	if err != nil || week < 1 || week > 53 {
		return 0, 0, fmt.Errorf("非法周期 %q：周号应为 01–53", period)
	}
	return year, week, nil
}

// periodRange 返回周期覆盖的 [start, end) 时间区间（本地时区 00:00 对齐）。
//
// 用「1 月 4 日必在 ISO 第 1 周」定位第 1 周的周一，再按周数平移；
// 平移后回代 ISOWeek 校验：2021 只有 52 周，`2021-W53` 必须在这里被拒绝，
// 而不是被算成一个跨到 2022 年、却仍叫 2021-W53 的假区间。
func periodRange(period string) (start, end time.Time, err error) {
	year, week, err := parsePeriodID(period)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	jan4 := time.Date(year, 1, 4, 0, 0, 0, 0, time.Local)
	// ISO 周从周一开始；Go 的 Weekday 里周日是 0，这里换算成「距本周周一几天」。
	offset := (int(jan4.Weekday()) + 6) % 7
	week1Monday := jan4.AddDate(0, 0, -offset)
	start = week1Monday.AddDate(0, 0, (week-1)*7)
	gotYear, gotWeek := start.ISOWeek()
	if gotYear != year || gotWeek != week {
		return time.Time{}, time.Time{}, fmt.Errorf("非法周期 %q：%d 年没有第 %d 个 ISO 周", period, year, week)
	}
	return start, start.AddDate(0, 0, 7), nil
}

// periodsDir 返回周期目录。dbPath 为空时退化为相对当前目录的 periods/，
// 与 store.DefaultPath 的语义保持一致（调用方一般直接传 st.Path()）。
func periodsDir(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "periods")
}

// periodMetricsPath 是 `<period>.metrics.md` 的完整路径。
func periodMetricsPath(dbPath, period string) string {
	return filepath.Join(periodsDir(dbPath), period+periodMetricsSuffix)
}

// periodSamplesPath 是 `<period>.samples.md` 的完整路径。
func periodSamplesPath(dbPath, period string) string {
	return filepath.Join(periodsDir(dbPath), period+periodSamplesSuffix)
}
