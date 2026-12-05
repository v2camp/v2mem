package rules

import "testing"

func TestReplayReportsRescuedFalseAcceptsAndFalseRejects(t *testing.T) {
	loaded := []Rule{{Scope: "*", Text: "drop:临时路径"}}
	samples := []Sample{
		{ID: "p1", Text: "临时路径不应记录", ShouldKeep: true},
		{ID: "p2", Text: "持久结论应保留", ShouldKeep: true},
		{ID: "n1", Text: "临时路径不应记录", ShouldKeep: false},
		{ID: "n2", Text: "持久结论应保留", ShouldKeep: false},
	}
	report := Replay(loaded, samples)
	if len(report.Rescued) != 1 || report.Rescued[0] != "p2" {
		t.Fatalf("rescued = %+v", report.Rescued)
	}
	if len(report.FalseRejects) != 1 || report.FalseRejects[0] != "p1" {
		t.Fatalf("false rejects = %+v", report.FalseRejects)
	}
	if len(report.FalseAccepts) != 1 || report.FalseAccepts[0] != "n2" {
		t.Fatalf("false accepts = %+v", report.FalseAccepts)
	}
	if report.Before != 4 || report.After != 2 {
		t.Fatalf("counts before=%d after=%d", report.Before, report.After)
	}
}

func TestReplayEmptySamples(t *testing.T) {
	report := Replay(nil, nil)
	if report.Before != 0 || report.After != 0 || len(report.Rescued) != 0 {
		t.Fatalf("report = %+v", report)
	}
}
