package machine

import "slices"

type Strength string

const (
	Cheap  Strength = "cheap"
	Strong Strength = "strong"
)

// Model is one model a worker offers.
type Model struct {
	Name     string   `json:"name"`
	Family   string   `json:"family"`
	Strength Strength `json:"strength"`
}

// MakerOf gives the duty whose work a checking duty judges.
func MakerOf(d Duty) (Duty, bool) {
	switch d {
	case CheckSpec:
		return Plan, true
	case CheckChanges:
		return Analyse, true
	case CheckTests, Ruling:
		return Tests, true
	case PlanReview:
		return Design, true
	case Audit, Judge:
		return Build, true
	case CheckDescription:
		return Describe, true
	}
	return "", false
}

// Need describes a job that wants a model.
type Need struct {
	Duty       Duty
	ImplFailed int
	Worked     []string // families that have worked on the piece
	Maker      Model    // who made the work being checked
	Avoid      string   // the model that last failed to run this job
	Builder    string   // the model that built last
}

// Choose picks the best of the offered models. Independence runs from 1 (a
// family new to the piece) to 4 (the maker's own model), and is 0 for a duty
// that checks nobody's work. It fails only when nothing is offered.
func Choose(n Need, offered []Model) (best Model, independence int, ok bool) {
	_, checks := MakerOf(n.Duty)
	want := Strong
	if n.Duty == Describe {
		want = Cheap
	}
	bestScore := 0
	for _, m := range offered {
		level := 0
		if checks {
			switch {
			case !slices.Contains(n.Worked, m.Family):
				level = 1
			case m.Family != n.Maker.Family:
				level = 2
			case m.Name != n.Maker.Name:
				level = 3
			default:
				level = 4
			}
		}
		score := level * 2
		if m.Strength != want {
			score++
		}
		if n.Duty == Build && n.ImplFailed >= 2 && m.Name == n.Builder {
			score += 50 // it has had its chance; let another model try
		}
		if m.Name == n.Avoid {
			score += 100
		}
		if !ok || score < bestScore {
			best, independence, bestScore, ok = m, level, score, true
		}
	}
	return
}
