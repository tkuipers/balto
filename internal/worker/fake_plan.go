package worker

import (
	"fmt"
	"slices"
	"strings"

	m "balto/internal/machine"
	"balto/internal/server"
)

// The scripted planner, reader and analyst. They know only toy specs: a sentence
// with cases in it ("basic numbers: 1=I 5=V") is a requirement, and so is one that
// starts with "judged:". They stand in for real models until stage 2.

type must func(out any, tool string, args any) error

func fakePlan(j server.Job, do string, v server.PieceView, call must) error {
	type object = map[string]any
	bad := do == DoBad
	switch j.Duty {
	case m.Plan:
		spec, changed, reply, ready := think(v)
		if changed {
			if err := call(nil, "update_spec", object{"base": v.Version, "spec": spec}); err != nil {
				return err
			}
		}
		if ready {
			return call(nil, "say_ready", object{"text": reply})
		}
		return call(nil, "send_message", object{"text": reply})

	case m.CheckSpec:
		findings := []server.Finding{}
		for _, r := range v.Spec.Requirements {
			words := strings.Fields(strings.ToLower(r.Text))
			switch {
			case bad:
				findings = append(findings, server.Finding{Requirement: r.Number, Problem: "this is not clear"})
			case !r.Judged && len(Cases(r.Text)) == 0:
				findings = append(findings, server.Finding{Requirement: r.Number, Problem: "there is no way to test this: it gives no cases"})
			case slices.Contains(words, "etc") || slices.Contains(words, "some"):
				findings = append(findings, server.Finding{Requirement: r.Number, Problem: "it is not clear which cases this covers"})
			}
		}
		return call(nil, "submit_spec_check", object{"findings": findings})

	case m.Analyse:
		l := compare(v.Spec, v.Existing)
		if bad && len(l.Items) > 0 {
			// A list that the server takes, but that the auditor should not.
			l.Items[0].Why = "BAD"
		}
		return call(nil, "submit_changes", l)

	case m.CheckChanges:
		wrong := slices.ContainsFunc(v.Changes.Items, func(i server.ChangeItem) bool { return i.Why == "BAD" })
		if bad || wrong {
			return call(nil, "submit_change_check", object{"pass": false, "reason": "the list does not match the spec"})
		}
		return call(nil, "submit_change_check", object{"pass": true})
	}
	return fmt.Errorf("the fake agent does not know the duty %q", j.Duty)
}

// think works through what has not been answered yet.
func think(v server.PieceView) (spec server.Spec, changed bool, reply string, ready bool) {
	spec = v.Spec
	spec.Requirements = slices.Clone(spec.Requirements)
	var said []string
	for _, x := range v.Messages {
		if x.ID <= v.Answered || x.Author == "planner" || x.Author == "balto" {
			continue
		}
		if x.Author != "tyler" {
			said = append(said, fmt.Sprintf("The %s says:\n%s\nHow do you want to settle that?", x.Author, x.Body))
			continue
		}
		for _, line := range strings.FieldsFunc(x.Body, func(r rune) bool { return r == ';' || r == '\n' }) {
			line = strings.TrimSpace(line)
			lower := strings.ToLower(line)
			switch {
			case line == "":
			case strings.HasPrefix(lower, "title:"):
				spec.Title, changed = strings.TrimSpace(line[6:]), true
				said = append(said, "Called it "+spec.Title+".")
			case strings.HasPrefix(lower, "judged:"):
				spec.Requirements = append(spec.Requirements, server.Requirement{Text: strings.TrimSpace(line[7:]), Judged: true})
				changed = true
				said = append(said, "Added that. Two auditors will judge it, since no test can.")
			case strings.HasPrefix(lower, "drop "):
				n := len(spec.Requirements)
				word := strings.TrimSpace(lower[5:])
				spec.Requirements = slices.DeleteFunc(spec.Requirements, func(r server.Requirement) bool {
					return strings.Contains(strings.ToLower(r.Text), word)
				})
				if len(spec.Requirements) == 0 && n > 0 {
					spec.Requirements = slices.Clone(v.Spec.Requirements)
					said = append(said, "That would leave nothing to build. Tell me what should replace it first.")
					continue
				}
				changed = changed || len(spec.Requirements) != n
				said = append(said, fmt.Sprintf("Dropped %d.", n-len(spec.Requirements)))
			case len(Cases(line)) > 0:
				if a, b, clash := contradiction(spec, line); clash {
					said = append(said, fmt.Sprintf("That contradicts what you said before: %s, and now %s. Which is right?", a, b))
					continue
				}
				spec.Requirements = append(spec.Requirements, server.Requirement{Text: line})
				changed = true
				said = append(said, "Added that.")
			case strings.Contains(lower, "that's all") || strings.Contains(lower, "done"):
				ready = true
			default:
				said = append(said, "What should it do with that? Give me cases, like 1=I.")
			}
		}
	}
	for i := range spec.Requirements {
		spec.Requirements[i].Number = 0
	}
	if len(spec.Requirements) == 0 {
		changed, ready = false, false
		if len(said) == 0 {
			said = append(said, "We have nothing to build yet. What should it convert?")
		}
	}
	if changed && spec.Title == "" {
		spec.Title = "A converter"
	}
	if ready {
		said = append(said, "I think this is ready. An auditor will read it cold, and then it is yours to sign off.")
	} else if changed {
		said = append(said, "Anything else?")
	}
	return spec, changed, strings.Join(said, " "), ready
}

func contradiction(spec server.Spec, line string) (before, now string, yes bool) {
	for _, n := range Cases(line) {
		for _, r := range spec.Requirements {
			for _, o := range Cases(r.Text) {
				if o.Input == n.Input && o.Expected != n.Expected {
					return o.Input + "=" + o.Expected, n.Input + "=" + n.Expected, true
				}
			}
		}
	}
	return "", "", false
}

// compare lists what a new spec means for the features that exist.
func compare(spec server.Spec, existing []server.Feature) server.ChangeList {
	l := server.ChangeList{Items: []server.ChangeItem{}, Clashes: []server.Clash{}}
	used := map[int]bool{}
	for _, r := range spec.Requirements {
		it := server.ChangeItem{Action: "add", Requirement: r.Number, Why: "it is new"}
		for i, f := range existing {
			if used[i] {
				continue
			}
			if f.Text == r.Text {
				it = server.ChangeItem{Action: "keep", Requirement: r.Number, Piece: f.Piece, Existing: f.Number}
			} else if _, _, differs := contradiction(server.Spec{Requirements: []server.Requirement{{Text: f.Text}}}, r.Text); differs {
				it = server.ChangeItem{Action: "change", Requirement: r.Number, Piece: f.Piece, Existing: f.Number, Why: "it should now give something else"}
			} else {
				continue
			}
			used[i] = true
			break
		}
		l.Items = append(l.Items, it)
	}
	for i, f := range existing {
		if !used[i] {
			l.Items = append(l.Items, server.ChangeItem{Action: "keep", Piece: f.Piece, Existing: f.Number})
		}
	}
	return l
}
