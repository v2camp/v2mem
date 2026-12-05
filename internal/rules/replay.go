package rules

// Sample is one AI-selected eviction item used for a rule replay. ShouldKeep
// is the AI's label: true means the item is a positive sample.
type Sample struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	ShouldKeep bool   `json:"should_keep"`
}

type ReplayReport struct {
	Before       int      `json:"before"`
	After        int      `json:"after"`
	Rescued      []string `json:"rescued,omitempty"`
	FalseAccepts []string `json:"false_accepts,omitempty"`
	FalseRejects []string `json:"false_rejects,omitempty"`
}

// Replay applies the deterministic rule filter to AI-selected samples. It
// reports both directions: positives rescued and negatives wrongly kept.
func Replay(loaded []Rule, samples []Sample) ReplayReport {
	report := ReplayReport{Before: len(samples)}
	for _, sample := range samples {
		decision := Filter(loaded, "", Event{Kind: "replay", Text: sample.Text})
		kept := !decision.Drop
		if kept {
			report.After++
		}
		switch {
		case sample.ShouldKeep && kept:
			report.Rescued = append(report.Rescued, sample.ID)
		case sample.ShouldKeep && !kept:
			report.FalseRejects = append(report.FalseRejects, sample.ID)
		case !sample.ShouldKeep && kept:
			report.FalseAccepts = append(report.FalseAccepts, sample.ID)
		}
	}
	return report
}
