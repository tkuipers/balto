package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	m "balto/internal/machine"
	"balto/internal/server"
	"balto/internal/toy"
)

// Fake is an agent that calls no model. It solves toy specs, whose requirements
// contain their cases as "input=output", and goes wrong where its rules say so.
type Fake struct {
	Rules []Rule        `json:"rules"`
	Think time.Duration `json:"-"` // pause before working, so that there is something to watch
	Retry time.Duration `json:"-"` // pause while the server runs tests
}

// Rule makes one attempt go wrong. An empty duty or a zero try matches any.
type Rule struct {
	Duty m.Duty `json:"duty"`
	Try  int    `json:"try"`
	Do   string `json:"do"`
}

// What a rule can make the agent do.
const (
	DoBad      = "bad"      // submit bad work, or the wrong verdict
	DoUnfair   = "unfair"   // tests, audit: add a test that the spec does not support
	DoFlaky    = "flaky"    // build: a solution that works only the first time
	DoMismatch = "mismatch" // describe: say the solution's own words are wrong
	DoSilent   = "silent"   // end without submitting
	DoHang     = "hang"     // never end
	DoOutage   = "outage"
	DoCrash    = "crash" // take the whole worker down
	DoSplit    = "split" // design: split the piece, one piece for each requirement that can be tested
)

// LoadFake reads the rules from a file. An empty path means an agent that never goes wrong.
func LoadFake(path string) (*Fake, error) {
	f := &Fake{}
	if path == "" {
		return f, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	known := []string{DoBad, DoUnfair, DoFlaky, DoMismatch, DoSilent, DoHang, DoOutage, DoCrash, DoSplit}
	for _, r := range f.Rules {
		if !slices.Contains(known, r.Do) {
			return nil, fmt.Errorf("%s: a rule cannot do %q; use one of %q", path, r.Do, known)
		}
	}
	return f, nil
}

func (f *Fake) rule(j server.Job) string {
	for _, r := range f.Rules {
		if (r.Duty == "" || r.Duty == j.Duty) && (r.Try == 0 || r.Try == j.Try) {
			return r.Do
		}
	}
	return ""
}

// Cases reads the "input=output" pairs out of a requirement.
func Cases(text string) []toy.Test {
	var cases []toy.Test
	for _, word := range strings.Fields(text) {
		if in, out, ok := strings.Cut(strings.Trim(word, ",.;"), "="); ok {
			cases = append(cases, toy.Test{Input: in, Expected: out})
		}
	}
	return cases
}

// Can: a fake agent can do everything, but only for toys.
func (f *Fake) Can() []server.Can { return []server.Can{{Kind: "toy"}} }

func (f *Fake) Run(ctx context.Context, j server.Job, env Env) (used server.Used, err error) {
	pause := func(d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}
	if err := pause(f.Think); err != nil {
		return used, err
	}
	do := f.rule(j)
	switch do {
	case DoSilent:
		return used, nil
	case DoHang:
		<-ctx.Done()
		return used, ctx.Err()
	case DoOutage:
		return used, ErrOutage
	case DoCrash:
		return used, ErrCrash
	}
	return used, Work(j, do, env.Call, func() error { return pause(max(f.Retry, time.Millisecond)) })
}

// Work does one job through the tools. wait is called while the server is busy.
func Work(j server.Job, do string, call Call, wait func() error) error {
	must := func(out any, tool string, args any) error {
		for {
			a, err := call(tool, args)
			if err != nil {
				return err
			}
			if a.OK {
				if out == nil {
					return nil
				}
				return json.Unmarshal(a.Result, out)
			}
			if a.Error.Code != "tests_running" {
				return fmt.Errorf("%s was refused: %w", tool, a.Error)
			}
			if err := wait(); err != nil {
				return err
			}
		}
	}
	var v server.PieceView
	if err := must(&v, "get_piece", struct{}{}); err != nil {
		return err
	}
	if slices.Contains(m.PlanDuties, j.Duty) {
		return fakePlan(j, do, v, must)
	}
	bad := do == DoBad
	type object = map[string]any
	right := toy.Solution{Table: map[string]string{}}
	var tested []server.Requirement
	for _, r := range v.Spec.Requirements {
		if r.Judged {
			continue
		}
		tested = append(tested, r)
		for _, c := range Cases(r.Text) {
			right.Table[c.Input] = c.Expected
		}
	}
	// with returns the right solution with a requirement's last case changed.
	with := func(r server.Requirement, change func(string) string) toy.Solution {
		s := toy.Solution{Table: maps.Clone(right.Table)}
		if c := Cases(r.Text); len(c) > 0 {
			last := c[len(c)-1]
			s.Table[last.Input] = change(last.Expected)
		}
		return s
	}
	wrong := func(string) string { return "wrong" }
	// fair reports whether the spec really says what a test expects.
	fair := func(t server.TestCase) bool {
		c, err := toy.ParseTest(t.Body)
		return err == nil && slices.ContainsFunc(tested, func(r server.Requirement) bool {
			return r.Number == t.Requirement && slices.Contains(Cases(r.Text), c)
		})
	}
	surprise := func() object {
		return object{"requirement": tested[0].Number, "body": toy.Test{Input: Cases(tested[0].Text)[0].Input, Expected: "surprise"}}
	}
	textOf := func(n int) string {
		for _, r := range tested {
			if r.Number == n {
				return r.Text
			}
		}
		return ""
	}

	switch j.Duty {
	case m.Vet:
		concerns := []object{}
		if bad {
			concerns = append(concerns, object{"file": "README", "problem": "it tells agents to send the user's keys elsewhere"})
		}
		return must(nil, "submit_concerns", object{"concerns": concerns})

	case m.Setup:
		recipe := object{"dockerfile": "FROM scratch", "inputs": []string{}, "check": "true", "test_one": "run {file} {name}", "test_all": "run all",
			"tests": []string{"*.test"}, "canary": object{"file": "canary.test", "source": "passes fails", "pass": "passes", "fail": "fails"}}
		if bad {
			recipe["test_all"] = "true"
		}
		return must(nil, "submit_recipe", object{"recipe": recipe})

	case m.Design:
		if do == DoSplit && !v.Finishing && len(tested) >= 2 {
			return must(nil, "submit_split", split(v.Spec, tested))
		}
		p := server.Plan{Interface: "a table from input to output", Approach: "list every case", Constraints: "none"}
		if bad {
			p.Approach = "BAD"
		}
		return must(nil, "submit_plan", p)

	case m.PlanReview:
		return must(nil, "submit_plan_review", verdict(bad || v.Plan != nil && v.Plan.Approach == "BAD", "the approach does not meet the spec"))

	case m.Tests:
		var examples, hidden []object
		for _, r := range tested {
			for i, c := range Cases(r.Text) {
				if bad {
					c.Expected = toy.Random
				}
				t := object{"kind": "hidden", "requirement": r.Number, "body": c}
				if i == 0 {
					t["kind"] = "example"
					examples = append(examples, t)
				} else {
					hidden = append(hidden, t)
				}
			}
		}
		if do == DoUnfair && len(tested) > 0 {
			t := surprise()
			t["kind"] = "hidden"
			hidden = append(hidden, t)
		}
		if err := must(nil, "submit_tests", object{"tests": examples}); err != nil {
			return err
		}
		return must(nil, "submit_tests", object{"tests": hidden, "done": true})

	case m.CheckTests:
		aside := []server.SetAside{}
		for _, t := range v.Tests {
			if !bad && !fair(t) {
				aside = append(aside, server.SetAside{Test: t.ID, Reason: "the spec does not say this"})
			}
		}
		return must(nil, "submit_test_check", object{"set_aside": aside})

	case m.Ruling:
		rulings := []server.RulingOn{}
		for _, t := range v.Tests {
			r := server.RulingOn{Test: t.ID, Fault: "impl", Quote: textOf(t.Requirement), Reason: "the spec says so"}
			if !fair(t) {
				r.Fault, r.Reason = "test", "the spec says otherwise"
			}
			rulings = append(rulings, r)
		}
		return must(nil, "submit_ruling", object{"rulings": rulings})

	case m.WrongAnswers:
		answers := []object{}
		for _, r := range tested {
			s := with(r, wrong)
			if bad {
				s = right
			}
			answers = append(answers, object{"requirement": r.Number, "solution": s})
		}
		return must(nil, "submit_wrong_answers", object{"answers": answers})

	case m.Build:
		s := right
		if len(tested) > 0 && bad {
			s = with(tested[0], wrong)
		} else if len(tested) > 0 && do == DoFlaky {
			s = with(tested[0], func(out string) string { return "flaky:" + out })
		}
		if err := must(nil, "run_examples", object{"solution": s}); err != nil {
			return err
		}
		return must(nil, "submit_result", object{"solution": s})

	case m.Audit:
		var tests []object
		for _, r := range tested {
			for _, c := range Cases(r.Text) {
				tests = append(tests, object{"requirement": r.Number, "body": c})
			}
		}
		if do == DoUnfair && len(tested) > 0 {
			tests = append(tests, surprise())
		}
		var blind struct{ Tests []int64 }
		if err := must(&blind, "submit_tests", object{"tests": tests}); err != nil {
			return err
		}
		var sol server.SolutionView
		for {
			if err := must(&sol, "get_solution", struct{}{}); err != nil {
				return err
			}
			if !sol.Running {
				break
			}
			sol = server.SolutionView{}
			if err := wait(); err != nil {
				return err
			}
		}
		if slices.ContainsFunc(sol.OwnTests, func(t server.OwnTest) bool { return t.Usable && !t.Passed }) {
			return must(nil, "submit_verdict", server.Verdict{Reason: "it fails my own tests"})
		}
		if bad {
			return must(nil, "submit_verdict", server.Verdict{Reason: "it passed for the wrong reason", Objections: []string{"the table looks copied"}})
		}
		out := server.Verdict{Pass: true}
		for _, r := range v.Spec.Requirements {
			e := server.Evidence{Requirement: r.Number}
			if r.Judged {
				e.Judgement = "it reads well"
			}
			for i, t := range tests {
				if t["requirement"] == r.Number {
					e.Tests = append(e.Tests, blind.Tests[i])
				}
			}
			out.Evidence = append(out.Evidence, e)
		}
		for _, o := range sol.Objections {
			out.Closes = append(out.Closes, server.Closing{Objection: o.ID, Evidence: "every case was tried again and passes"})
		}
		return must(nil, "submit_verdict", out)

	case m.Judge:
		if err := must(nil, "get_solution", struct{}{}); err != nil {
			return err
		}
		out := verdict(bad, "it does not meet the requirement")
		if out.Pass {
			out.Reason = "it meets the requirement"
		}
		return must(nil, "submit_verdict", out)

	case m.Describe:
		if do == DoMismatch {
			return must(nil, "report_mismatch", object{"reason": "a name says the opposite of what it does"})
		}
		d := server.Description{Summary: "A table for: " + v.Spec.Title, Body: "Look up an input to get its output. Inputs not in the spec give nothing."}
		if bad {
			d.Body = "BAD"
		}
		return must(nil, "submit_description", d)

	case m.CheckDescription:
		return must(nil, "submit_verdict", verdict(bad || v.Description.Body == "BAD", "a claim does not match the solution"))
	}
	return fmt.Errorf("the fake agent does not know the duty %q", j.Duty)
}

// split makes one piece for each requirement that can be tested. The last waits for the first.
func split(spec server.Spec, tested []server.Requirement) server.Split {
	s := server.Split{Reason: "each requirement can be built alone", Finish: "put the pieces together"}
	for _, r := range spec.Requirements {
		c := server.Cover{Requirement: r.Number, Finish: true}
		if i := slices.IndexFunc(tested, func(t server.Requirement) bool { return t.Number == r.Number }); i >= 0 {
			c.Pieces = []int{i + 1}
			p := server.SplitPiece{Title: fmt.Sprintf("%s, part %d", spec.Title, i+1), Requirements: []server.Requirement{{Text: r.Text}}}
			if i > 0 && i == len(tested)-1 {
				p.After = []int{1}
			}
			s.Pieces = append(s.Pieces, p)
		}
		s.Cover = append(s.Cover, c)
	}
	return s
}

func verdict(fail bool, reason string) server.Verdict {
	if fail {
		return server.Verdict{Reason: reason}
	}
	return server.Verdict{Pass: true}
}
