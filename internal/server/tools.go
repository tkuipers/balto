package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"balto/internal/engine"
	"balto/internal/kind"
	m "balto/internal/machine"
	"balto/internal/store"
)

// Answer is what every tool call returns.
type Answer struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// toolsFor lists what each duty may call.
var toolsFor = map[m.Duty][]string{
	m.Plan:             {"get_piece", "get_project", "update_spec", "send_message", "say_ready"},
	m.CheckSpec:        {"get_piece", "submit_spec_check"},
	m.Analyse:          {"get_piece", "get_project", "submit_changes"},
	m.CheckChanges:     {"get_piece", "submit_change_check"},
	m.Design:           {"get_piece", "submit_plan", "submit_split"},
	m.PlanReview:       {"get_piece", "submit_plan_review"},
	m.Tests:            {"get_piece", "submit_tests"},
	m.CheckTests:       {"get_piece", "submit_test_check"},
	m.Ruling:           {"get_piece", "submit_ruling"},
	m.WrongAnswers:     {"get_piece", "submit_wrong_answers"},
	m.Build:            {"get_piece", "run_examples", "submit_result"},
	m.Audit:            {"get_piece", "submit_tests", "get_solution", "submit_verdict"},
	m.Judge:            {"get_piece", "get_solution", "submit_verdict"},
	m.Describe:         {"get_piece", "submit_description", "report_mismatch"},
	m.CheckDescription: {"get_piece", "get_solution", "submit_verdict"},
	m.Setup:            {"get_piece", "submit_recipe"},
	m.Vet:              {"get_piece", "submit_concerns"},
}

// later lists the tools of the design that do not exist yet.
var later = []string{"search_accepted", "get_accepted", "report_accepted", "dispute",
	"request_cleanup", "pass_review", "submit_fake", "need_piece", "run_in_sandbox"}

// Word limits (starting values).
const (
	specWords        = 400
	planWords        = 600
	summaryWords     = 30
	descriptionWords = 250
	objectionWords   = 150
	rulingWords      = 200
)

func tooLong(what, text string, limit int) *Error {
	if n := len(strings.Fields(text)); n > limit {
		return refuse("too_long", "%s is %d words; the limit is %d", what, n, limit)
	}
	return nil
}

func decode(args json.RawMessage, v any) *Error {
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return refuse("bad_arguments", "the arguments do not fit this tool: %v", err)
	}
	return nil
}

// call is one tool call, made in one writing transaction.
type call struct {
	s      *Server
	tx     *store.Tx
	p      *engine.Piece
	a      *attempt
	recipe json.RawMessage // how the project is built and tested, as last proved
}

// Tool answers one tool call. The answer is stored in the transaction that makes
// the change, so a repeated call id gets the same answer and changes nothing.
func (s *Server) Tool(ctx context.Context, session, token, callID, tool string, args json.RawMessage) (Answer, error) {
	if callID == "" {
		return Answer{}, refuse("bad_request", "a tool call needs a call id")
	}
	var ans Answer
	err := s.db.Write(ctx, "tool "+tool, func(tx *store.Tx) error {
		ans = Answer{}
		a, err := s.authorize(tx, session, token)
		if err != nil {
			return err
		}
		p, err := engine.Lock(tx, a.Piece)
		if err != nil {
			return err
		}
		if a.Outcome != nil && *a.Outcome != "done" {
			return refuse(CodeRevoked, "this job was taken away")
		}
		stored, err := store.First[store.ToolCall](tx, store.Where{"attempt_id": a.ID, "call_id": callID})
		if err == nil {
			return json.Unmarshal(stored.Answer, &ans)
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if a.Outcome != nil {
			return refuse(CodeRevoked, "this job is finished")
		}

		var result any
		err = tx.Nested(func(sub *store.Tx) (err error) {
			result, err = (&call{s: s, tx: sub, p: p, a: a}).run(ctx, tool, args)
			return err
		})
		var refused *Error
		if errors.As(err, &refused) {
			ans.Error = refused
		} else if err != nil {
			return err
		} else {
			ans.OK = true
			if ans.Result, err = json.Marshal(result); err != nil {
				return err
			}
		}
		b, err := json.Marshal(ans)
		if err != nil {
			return err
		}
		return store.Add(tx, &store.ToolCall{AttemptID: a.ID, CallID: callID, Tool: tool, Answer: b, At: s.now()})
	})
	return ans, err
}

func (c *call) run(ctx context.Context, tool string, args json.RawMessage) (any, error) {
	if !slices.Contains(toolsFor[c.a.Key.Duty], tool) {
		if slices.Contains(later, tool) {
			return nil, refuse("not_available_yet", "%s does not exist yet", tool)
		}
		return nil, refuse("not_allowed", "a %s job cannot call %s", c.a.Key.Duty, tool)
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	var err error
	if c.recipe, err = store.Recipe(c.tx, c.p.ProjectID); err != nil {
		return nil, err
	}
	switch tool {
	case "submit_recipe":
		return c.submitRecipe(ctx, args)
	case "submit_concerns":
		return c.submitConcerns(ctx, args)
	case "get_project":
		return c.s.features(ctx, c.tx, c.p.ProjectID)
	case "update_spec":
		return c.updateSpec(ctx, args)
	case "send_message", "say_ready":
		return c.reply(ctx, args, tool == "say_ready")
	case "submit_spec_check":
		return c.submitSpecCheck(ctx, args)
	case "submit_changes":
		return c.submitChanges(ctx, args)
	case "submit_change_check":
		return c.submitChangeCheck(ctx, args)
	case "get_piece":
		return c.getPiece(ctx)
	case "get_solution":
		return c.getSolution(ctx)
	case "run_examples":
		return c.runExamples(ctx, args)
	case "submit_plan":
		return c.submitPlan(ctx, args)
	case "submit_split":
		return c.submitSplit(ctx, args)
	case "submit_plan_review":
		return c.submitVerdict(ctx, args)
	case "submit_tests":
		return c.submitTests(ctx, args)
	case "submit_test_check":
		return c.submitTestCheck(ctx, args)
	case "submit_ruling":
		return c.submitRuling(ctx, args)
	case "submit_wrong_answers":
		return c.submitWrongAnswers(ctx, args)
	case "submit_result":
		return c.submitResult(ctx, args)
	case "submit_verdict":
		return c.submitVerdict(ctx, args)
	case "submit_description":
		return c.submitDescription(ctx, args)
	case "report_mismatch":
		return c.reportMismatch(ctx, args)
	}
	return nil, fmt.Errorf("tool %s has no code", tool)
}

func (c *call) apply(ctx context.Context, kind m.Kind, artifact int64, reason string) error {
	return engine.Apply(c.tx, c.p, engine.Change{Event: m.Event{Kind: kind, Job: c.a.Key}, Artifact: artifact,
		Attempt: c.a.ID, Reason: reason}, c.s.now())
}

type none struct{}

// What agents see.

type Requirement struct {
	Number int    `json:"number"`
	Text   string `json:"text"`
	Judged bool   `json:"judged,omitempty"`
}

type Spec struct {
	Title        string        `json:"title"`
	Requirements []Requirement `json:"requirements"`
	OutOfScope   string        `json:"out_of_scope,omitempty"`
	Assumptions  []string      `json:"assumptions,omitempty"`
}

type Plan struct {
	Interface   string `json:"interface"`
	Approach    string `json:"approach"`
	Constraints string `json:"constraints"`
	Patch       string `json:"patch,omitempty"` // for code: the new functions, empty
}

type TestCase struct {
	ID          int64           `json:"id,omitempty"`
	Kind        string          `json:"kind,omitempty"`
	Requirement int             `json:"requirement"`
	Body        json.RawMessage `json:"body"`
	Passes      bool            `json:"already_passes,omitempty"` // before anything is built for this piece
}

// OwnTest is one of an auditor's own tests, and how it went.
type OwnTest = store.OwnTest

type Objection struct {
	ID   int64  `json:"id"`
	Text string `json:"text"`
}

type Description struct {
	Summary string `json:"summary"`
	Body    string `json:"body"`
}

type TestCount struct {
	Requirement int `json:"requirement"`
	Passed      int `json:"tests_passed"`
}

type PieceView struct {
	Spec        Spec            `json:"spec"`
	Guidance    string          `json:"guidance,omitempty"`
	Judge       int             `json:"judge_requirement,omitempty"`
	Interface   string          `json:"interface,omitempty"`
	Plan        *Plan           `json:"plan,omitempty"`
	Examples    []TestCase      `json:"examples,omitempty"`
	Tests       []TestCase      `json:"tests,omitempty"` // those to check or to rule on
	Solution    json.RawMessage `json:"solution,omitempty"`
	TestCounts  []TestCount     `json:"test_counts,omitempty"`
	Description *Description    `json:"description,omitempty"`
	Failures    []string        `json:"earlier_failures,omitempty"`
	Stub        string          `json:"empty_functions,omitempty"` // for code: the plan's patch
	Recipe      json.RawMessage `json:"recipe,omitempty"`          // for code: how the project is built and tested
	Checked     string          `json:"checked_up_to,omitempty"`   // for a check of the code: the commit that was checked last
	Changed     []string        `json:"changed_since,omitempty"`   // and the files that changed since then

	// For a piece that is split, or part of a split.
	Finishing bool        `json:"finishing,omitempty"` // it is being finished on top of its pieces, which have landed
	Split     *Split      `json:"split,omitempty"`     // the split to review, or the one it is being finished after
	Pieces    []PieceInfo `json:"pieces,omitempty"`    // its own pieces
	After     []PieceInfo `json:"after,omitempty"`     // the pieces it comes after, which are accepted

	// For a conversation.
	Version  int         `json:"spec_version,omitempty"`
	Messages []Message   `json:"messages,omitempty"`
	Answered int64       `json:"answered_up_to,omitempty"` // messages after this one still need an answer
	Alone    bool        `json:"unattended,omitempty"`     // the user is away: settle everything that can be settled without them
	Existing []Feature   `json:"existing,omitempty"`
	Changes  *ChangeList `json:"changes,omitempty"`
}

func (s *Server) spec(ctx context.Context, tx *store.Tx, id int64) (sp Spec, err error) {
	row, err := store.Get[store.Spec](tx, id)
	if err != nil {
		return
	}
	sp.Title, sp.OutOfScope, sp.Assumptions = row.Title, row.OutOfScope, []string(row.Assumptions)
	reqs, err := store.Find[store.Requirement](tx, store.Where{"spec_id": id}, "number")
	sp.Requirements = []Requirement{}
	for _, r := range reqs {
		sp.Requirements = append(sp.Requirements, Requirement{Number: r.Number, Text: r.Text, Judged: r.Judged})
	}
	return
}

// testCase is what an agent sees of a test.
func testCase(t store.Test) TestCase {
	return TestCase{ID: t.ID, Kind: t.Kind, Requirement: t.Requirement, Body: t.Body, Passes: t.AlreadyPasses}
}

func testCases(ts []store.Test, err error) ([]TestCase, error) {
	out := []TestCase{}
	for _, t := range ts {
		out = append(out, testCase(t))
	}
	return out, err
}

// solution returns a result's solution.
func solution(tx *store.Tx, id *int64) (json.RawMessage, error) {
	if id == nil {
		return nil, store.ErrNotFound
	}
	r, err := store.Get[store.Result](tx, *id)
	if err != nil {
		return nil, err
	}
	return r.Solution, nil
}

func (c *call) getPiece(ctx context.Context) (v PieceView, err error) {
	if c.p.Kind == "plan" {
		return c.getConversation(ctx)
	}
	if v.Spec, err = c.s.spec(ctx, c.tx, c.p.SpecID); err != nil {
		return
	}
	v.Recipe = c.recipe
	switch c.a.Key.Duty {
	case m.Setup:
		return c.getSetup(ctx, v)
	case m.Vet:
		return c.getVet(ctx, v)
	}
	var plan Plan
	if c.p.PlanID != nil {
		var l *store.Plan
		if l, err = store.Get[store.Plan](c.tx, *c.p.PlanID); err != nil {
			return
		}
		plan = Plan{Interface: l.Interface, Approach: l.Approach, Constraints: l.Constraints}
	}
	duty := c.a.Key.Duty
	if duty != m.Design {
		v.Stub = c.p.Stub
	}
	switch duty {
	case m.Design, m.Tests, m.Build:
		v.Guidance = c.p.Guidance
	}
	v.Finishing = c.p.Finishing
	if v.After, err = store.PiecesBefore(c.tx, c.p.ID); err != nil {
		return
	}
	if (duty == m.Design || duty == m.PlanReview) && c.p.Finishing {
		if v.Split, err = lastSplit(ctx, c.tx, c.p.ID); err != nil {
			return
		}
		if v.Pieces, err = store.PiecesOf(c.tx, c.p.ID); err != nil {
			return
		}
	}
	switch duty {
	case m.PlanReview:
		v.Plan = &plan
		var sp *Split
		if sp, err = planSplit(ctx, c.tx, c.p.PlanID); err != nil {
			return
		} else if sp != nil {
			v.Plan, v.Split = nil, sp
		}
	case m.Tests, m.WrongAnswers, m.Audit:
		v.Interface = plan.Interface
		if duty == m.WrongAnswers && c.p.ResultID != nil { // a late breaker works on the solution
			if v.Solution, err = solution(c.tx, c.p.ResultID); err != nil {
				return
			}
		}
	case m.CheckTests:
		v.Interface = plan.Interface
		if v.Tests, err = c.testsToCheck(ctx); err != nil {
			return
		}
	case m.Ruling:
		v.Interface = plan.Interface
		if v.Solution, err = solution(c.tx, c.p.ResultID); err != nil {
			return
		}
		if v.Tests, err = testCases(store.Find[store.Test](c.tx, store.Where{"piece_id": c.p.ID, "questioned": true}, "id")); err != nil {
			return
		}
	case m.Judge:
		v.Interface, v.Judge = plan.Interface, m.JudgeRequirement(c.a.Key.Slot)
		if c.p.Work != "toy" {
			if v.Solution, err = solution(c.tx, c.p.ResultID); err != nil {
				return
			}
		}
	case m.Build:
		v.Plan = &plan
		if v.Examples, err = c.examples(ctx); err != nil {
			return
		}
		// The last attempt, so that impl can mend it instead of starting over.
		var last *store.Result
		if last, err = store.First[store.Result](c.tx, store.Where{"piece_id": c.p.ID}, "id desc"); err == nil {
			v.Solution = last.Solution
		} else if !errors.Is(err, store.ErrNotFound) {
			return
		}
		err = nil
	case m.Describe, m.CheckDescription:
		v.Interface = plan.Interface
		if v.Solution, err = solution(c.tx, c.p.ResultID); err != nil {
			return
		}
		var active []store.Test
		if active, err = store.ActiveTests(c.tx, c.p.ID); err != nil {
			return
		}
		count := map[int]int{}
		for _, t := range active {
			count[t.Requirement]++
		}
		for _, r := range slices.Sorted(maps.Keys(count)) {
			v.TestCounts = append(v.TestCounts, TestCount{Requirement: r, Passed: count[r]})
		}
		if duty == m.CheckDescription {
			if c.p.DescID == nil {
				return v, store.ErrNotFound
			}
			var d *store.Description
			if d, err = store.Get[store.Description](c.tx, *c.p.DescID); err != nil {
				return
			}
			v.Description = &Description{Summary: d.Summary, Body: d.Body}
		}
	}
	// A maker sees why its own role's earlier work was sent back, and nobody else's.
	if _, checks := m.MakerOf(duty); !checks {
		v.Failures, err = store.Reasons(c.tx, c.p.ID, string(duty.Role()))
		return
	}
	return v, nil
}

// examples returns QA's example tests, including those of a QA job that has not finished yet.
func (c *call) examples(ctx context.Context) ([]TestCase, error) {
	return testCases(store.Examples(c.tx, c.p.ID))
}

type SolutionView struct {
	Plan       Plan            `json:"plan"`
	Solution   json.RawMessage `json:"solution"`
	Tests      []TestCase      `json:"tests"`
	Objections []Objection     `json:"open_objections"`
	OwnTests   []OwnTest       `json:"own_tests,omitempty"`
	Running    bool            `json:"own_tests_running,omitempty"`
}

func (c *call) getSolution(ctx context.Context) (v SolutionView, err error) {
	if c.a.Key.Duty == m.Audit && !c.a.BlindLocked {
		return v, refuse("blind_tests_first", "submit your blind tests first; they are locked before you see the solution")
	}
	if c.p.PlanID == nil {
		return v, store.ErrNotFound
	}
	l, err := store.Get[store.Plan](c.tx, *c.p.PlanID)
	if err != nil {
		return
	}
	v.Plan = Plan{Interface: l.Interface, Approach: l.Approach, Constraints: l.Constraints}
	if v.Solution, err = solution(c.tx, c.p.ResultID); err != nil {
		return
	}
	if v.Tests, err = testCases(store.ActiveTests(c.tx, c.p.ID)); err != nil {
		return
	}
	if v.Objections, err = c.openObjections(ctx); err != nil {
		return
	}
	if c.a.Key.Duty == m.Audit {
		if v.Running, err = c.running(ctx); err != nil {
			return
		}
		v.OwnTests, err = c.ownTests(ctx, c.a.ID)
	}
	return
}

func (c *call) running(ctx context.Context) (bool, error) {
	return store.Exists[store.TestRun](c.tx, store.Where{"piece_id": c.p.ID, "purpose": "audit", "status": []string{"queued", "running"}})
}

// ownTests returns how an audit's own tests went on the current result.
func (c *call) ownTests(ctx context.Context, attempt int64) ([]OwnTest, error) {
	return store.OwnTests(c.tx, attempt, c.p.ResultID)
}

func (c *call) openObjections(ctx context.Context) ([]Objection, error) {
	rows, err := store.Find[store.Objection](c.tx, store.Where{"piece_id": c.p.ID, "closed_by": nil}, "id")
	out := []Objection{}
	for _, o := range rows {
		out = append(out, Objection{ID: o.ID, Text: o.Body})
	}
	return out, err
}

type ExampleResult struct {
	TestCase
	Passed  bool   `json:"passed"`
	Failure string `json:"failure,omitempty"`
	Got     string `json:"got"`
}

// runExamples runs toy work while the write lock is held, which is fine because it
// takes no time. Real work in stage 2 must not.
func (c *call) runExamples(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		Solution json.RawMessage `json:"solution"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	k, err := c.s.kind(c.p.Work)
	if err != nil {
		return nil, err
	}
	if err := k.CheckSolution(ctx, c.ground(), in.Solution); err != nil {
		return nil, refuse("bad_arguments", "%v", err)
	}
	tests, err := c.examples(ctx)
	if err != nil {
		return nil, err
	}
	out := []ExampleResult{}
	bodies := []json.RawMessage{}
	for _, t := range tests {
		bodies = append(bodies, t.Body)
	}
	runs, err := k.Run(ctx, c.ground(), in.Solution, bodies, 1)
	if err != nil {
		return nil, err
	}
	for i, t := range tests {
		o := runs[i][0]
		out = append(out, ExampleResult{t, o.Failure == "", o.Failure, o.Got})
	}
	return map[string]any{"examples": out}, nil
}

// ground is what this job's piece stands on.
func (c *call) ground() kind.Ground {
	return kind.Ground{Project: c.p.ProjectID, Base: c.p.Base, Empty: c.p.Stub, Recipe: c.recipe}
}

func (c *call) submitPlan(ctx context.Context, args json.RawMessage) (any, error) {
	var in Plan
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if c.p.Work == "toy" && in.Patch != "" {
		return nil, refuse("bad_arguments", "a toy has no code")
	} else if c.p.Work != "toy" {
		mine, err := store.Get[store.Attempt](c.tx, c.a.ID)
		if err != nil {
			return nil, err
		}
		c.p.Base, c.p.Stub = mine.Base, in.Patch
		k, err := c.s.kind(c.p.Work)
		if err != nil {
			return nil, err
		}
		if err := k.CheckSolution(ctx, c.ground(), k.Empty(c.ground())); err != nil {
			return nil, refuse("bad_patch", "%v", err)
		}
	}
	if in.Interface == "" || in.Approach == "" {
		return nil, refuse("bad_arguments", "a plan needs an interface and an approach")
	}
	if e := tooLong("the plan", in.Interface+" "+in.Approach+" "+in.Constraints, planWords); e != nil {
		return nil, e
	}
	l := store.Plan{PieceID: c.p.ID, AttemptID: c.a.ID, Interface: in.Interface, Approach: in.Approach, Constraints: in.Constraints, Patch: in.Patch}
	if err := store.Add(c.tx, &l); err != nil {
		return nil, err
	}
	return none{}, c.apply(ctx, m.PlanSubmitted, l.ID, "")
}

// tested returns the numbers of the requirements that code can test, and of all of them.
func (c *call) tested(ctx context.Context) (tested, all []int, err error) {
	sp, err := c.s.spec(ctx, c.tx, c.p.SpecID)
	for _, r := range sp.Requirements {
		all = append(all, r.Number)
		if !r.Judged {
			tested = append(tested, r.Number)
		}
	}
	return
}

func (c *call) submitTests(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		Tests []TestCase `json:"tests"`
		Done  bool       `json:"done"` // QA only: no more tests will follow
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	k, err := c.s.kind(c.p.Work)
	if err != nil {
		return nil, err
	}
	tested, _, err := c.tested(ctx)
	if err != nil {
		return nil, err
	}
	audit := c.a.Key.Duty == m.Audit
	allowed, as := []string{"example", "hidden"}, ""
	if audit {
		if in.Done {
			return nil, refuse("bad_arguments", "done is for QA; an audit ends with submit_verdict")
		}
		allowed, as = []string{""}, "targeted"
		if !c.a.BlindLocked {
			as = "blind"
		}
	}
	covered := map[int]bool{}
	for i, t := range in.Tests {
		if t.ID != 0 || !slices.Contains(allowed, t.Kind) {
			return nil, refuse("bad_arguments", "test %d: leave out the id, and use only these kinds: %q", i+1, allowed)
		}
		if !slices.Contains(tested, t.Requirement) {
			return nil, refuse("bad_arguments", "test %d: there is no tested requirement %d", i+1, t.Requirement)
		}
		if err := k.CheckTest(c.ground(), t.Body); err != nil {
			return nil, refuse("bad_arguments", "test %d: %v", i+1, err)
		}
		covered[t.Requirement] = true
	}
	if f, ok := k.(kind.Fresh); ok && c.p.Work != "toy" {
		for i, t := range in.Tests {
			p, err := f.Existing(ctx, c.ground(), t.Body)
			if err != nil {
				return nil, err
			}
			if p != "" {
				return nil, refuse("file_exists", "test %d: %s is already part of the project; put the test in a new file", i+1, p)
			}
		}
	}
	added := []int64{}
	for _, t := range in.Tests {
		if as != "" {
			t.Kind = as
		}
		var result *int64
		if audit {
			result = c.p.ResultID
		}
		row := store.Test{PieceID: c.p.ID, AttemptID: c.a.ID, Kind: t.Kind, Requirement: t.Requirement, Body: t.Body, ResultID: result, AlreadyPasses: t.Passes}
		if err := store.Add(c.tx, &row); err != nil {
			return nil, err
		}
		added = append(added, row.ID)
	}
	if audit {
		if as == "blind" {
			if r := missing(tested, covered); r != 0 {
				return nil, refuse("not_covered", "the blind tests must cover every tested requirement; %d has none", r)
			}
			if err := store.Set[store.Attempt](c.tx, c.a.ID, store.Fields{"blind_locked": true}); err != nil {
				return nil, err
			}
		}
		if len(added) > 0 {
			if c.p.ResultID == nil {
				return nil, refuse("no_result", "there is no result to test")
			}
			if err := store.Add(c.tx, &store.TestRun{PieceID: c.p.ID, Purpose: "audit", ResultID: *c.p.ResultID, AttemptID: &c.a.ID,
				TestsAttempt: c.p.TestsAttempt, Status: "queued", CreatedAt: c.s.now()}); err != nil {
				return nil, err
			}
		}
		return map[string]any{"tests": added}, nil
	}
	if !in.Done {
		return map[string]any{"tests": added}, nil
	}
	mine, err := store.Find[store.Test](c.tx, store.Where{"attempt_id": c.a.ID})
	if err != nil {
		return nil, err
	}
	for _, t := range mine {
		covered[t.Requirement] = true
	}
	if r := missing(tested, covered); r != 0 {
		return nil, refuse("not_covered", "requirement %d has no test", r)
	}
	return map[string]any{"tests": added}, c.apply(ctx, m.TestsSubmitted, 0, "")
}

func missing(want []int, have map[int]bool) int {
	for _, r := range want {
		if !have[r] {
			return r
		}
	}
	return 0
}

func (c *call) submitWrongAnswers(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		Answers []struct {
			Requirement int             `json:"requirement"`
			Solution    json.RawMessage `json:"solution"`
		} `json:"answers"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	k, err := c.s.kind(c.p.Work)
	if err != nil {
		return nil, err
	}
	tested, _, err := c.tested(ctx)
	if err != nil {
		return nil, err
	}
	covered := map[int]bool{}
	for i, a := range in.Answers {
		if !slices.Contains(tested, a.Requirement) {
			return nil, refuse("bad_arguments", "answer %d: there is no tested requirement %d", i+1, a.Requirement)
		}
		if err := k.CheckWrong(ctx, c.ground(), a.Solution); err != nil {
			return nil, refuse("bad_arguments", "answer %d: %v", i+1, err)
		}
		covered[a.Requirement] = true
		if err := store.Add(c.tx, &store.WrongAnswer{PieceID: c.p.ID, AttemptID: c.a.ID, Requirement: a.Requirement, Solution: a.Solution}); err != nil {
			return nil, err
		}
	}
	if r := missing(tested, covered); r != 0 {
		return nil, refuse("not_covered", "requirement %d has no wrong answer", r)
	}
	return none{}, c.apply(ctx, m.WrongSubmitted, 0, "")
}

func (c *call) submitResult(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		Solution json.RawMessage `json:"solution"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	k, err := c.s.kind(c.p.Work)
	if err != nil {
		return nil, err
	}
	if err := k.CheckSolution(ctx, c.ground(), in.Solution); err != nil {
		return nil, refuse("bad_arguments", "%v", err)
	}
	r := store.Result{PieceID: c.p.ID, AttemptID: c.a.ID, Solution: in.Solution, CreatedAt: c.s.now()}
	if err := store.Add(c.tx, &r); err != nil {
		return nil, err
	}
	return none{}, c.apply(ctx, m.ResultSubmitted, r.ID, "")
}

func (c *call) submitDescription(ctx context.Context, args json.RawMessage) (any, error) {
	var in Description
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if strings.TrimSpace(in.Summary) == "" || strings.TrimSpace(in.Body) == "" {
		return nil, refuse("bad_arguments", "a description needs a summary and a body")
	}
	if e := tooLong("the summary", in.Summary, summaryWords); e != nil {
		return nil, e
	}
	if e := tooLong("the description", in.Body, descriptionWords); e != nil {
		return nil, e
	}
	if c.p.ResultID == nil {
		return nil, refuse("no_result", "there is no result to describe")
	}
	d := store.Description{PieceID: c.p.ID, ResultID: *c.p.ResultID, AttemptID: c.a.ID, Summary: in.Summary, Body: in.Body}
	if err := store.Add(c.tx, &d); err != nil {
		return nil, err
	}
	return none{}, c.apply(ctx, m.DescSubmitted, d.ID, "")
}

func (c *call) reportMismatch(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		Reason string `json:"reason"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if strings.TrimSpace(in.Reason) == "" {
		return nil, refuse("bad_arguments", "say what does not match")
	}
	if e := tooLong("the reason", in.Reason, objectionWords); e != nil {
		return nil, e
	}
	return none{}, c.apply(ctx, m.MismatchReported, 0, "the technical writer found that the solution's own words are wrong: "+in.Reason)
}

// Evidence names what proves one requirement.
type Evidence struct {
	Requirement int     `json:"requirement"`
	Tests       []int64 `json:"tests,omitempty"`
	Judgement   string  `json:"judgement,omitempty"`
}

type Closing struct {
	Objection int64  `json:"objection"`
	Evidence  string `json:"evidence"`
}

type Verdict struct {
	Pass       bool       `json:"pass"`
	Reason     string     `json:"reason,omitempty"`
	Evidence   []Evidence `json:"evidence,omitempty"`
	Objections []string   `json:"objections,omitempty"`
	Closes     []Closing  `json:"closes,omitempty"`
}

// submitVerdict takes the verdict of every checking duty.
func (c *call) submitVerdict(ctx context.Context, args json.RawMessage) (any, error) {
	var in Verdict
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	duty := c.a.Key.Duty
	if duty != m.Audit && len(in.Evidence)+len(in.Objections)+len(in.Closes) > 0 {
		return nil, refuse("bad_arguments", "only an audit gives evidence and objections")
	}
	if (!in.Pass || duty == m.Judge) && strings.TrimSpace(in.Reason) == "" {
		return nil, refuse("bad_arguments", "give the reason for this verdict")
	}
	if e := tooLong("the reason", in.Reason, objectionWords); e != nil {
		return nil, e
	}
	if duty == m.Audit {
		if err := c.checkAudit(ctx, in); err != nil {
			return nil, err
		}
	}
	var plan, result, desc *int64
	var yes, no m.Kind
	switch duty {
	case m.PlanReview:
		plan, yes, no = c.p.PlanID, m.PlanApproved, m.PlanRejected
	case m.Audit:
		result, yes, no = c.p.ResultID, m.AuditPassed, m.AuditFailed
	case m.Judge:
		result, yes, no = c.p.ResultID, m.JudgePassed, m.JudgeFailed
		in.Reason = fmt.Sprintf("requirement %d: %s", m.JudgeRequirement(c.a.Key.Slot), in.Reason)
	case m.CheckDescription:
		desc, yes, no = c.p.DescID, m.DescApproved, m.DescRejected
	}
	evidence, closes := in.Evidence, in.Closes
	if evidence == nil {
		evidence = []Evidence{}
	}
	if closes == nil {
		closes = []Closing{}
	}
	ev, _ := json.Marshal(evidence)
	cl, _ := json.Marshal(closes)
	if err := store.Add(c.tx, &store.Verdict{PieceID: c.p.ID, AttemptID: c.a.ID, Duty: string(duty), Slot: c.a.Key.Slot, Passed: in.Pass,
		PlanID: plan, ResultID: result, DescriptionID: desc, Evidence: ev, Closes: cl, Reason: in.Reason, Independence: c.a.Independence}); err != nil {
		return nil, err
	}
	for _, o := range in.Objections {
		if err := store.Add(c.tx, &store.Objection{PieceID: c.p.ID, RaisedBy: c.a.ID, Body: o}); err != nil {
			return nil, err
		}
	}
	if duty == m.Audit {
		own, err := c.ownTests(ctx, c.a.ID)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(own, func(t OwnTest) bool { return t.Usable }) {
			return none{}, c.apply(ctx, m.AuditSubmitted, 0, "")
		}
		return none{}, c.endAudit(ctx, c.a.ID)
	}
	if in.Pass && duty == m.PlanReview {
		sp, err := planSplit(ctx, c.tx, c.p.PlanID)
		if err != nil {
			return nil, err
		}
		if sp != nil {
			if err := c.makePieces(ctx, sp); err != nil {
				return nil, err
			}
			return none{}, engine.Apply(c.tx, c.p, engine.Change{Event: m.Event{Kind: m.PlanApproved, Split: true}, Attempt: c.a.ID, Reason: in.Reason}, c.s.now())
		}
	}
	if in.Pass {
		return none{}, c.apply(ctx, yes, 0, in.Reason)
	}
	return none{}, c.apply(ctx, no, 0, strings.Join(append([]string{in.Reason}, in.Objections...), "; "))
}

// checkAudit refuses a verdict that does not prove what it claims.
func (c *call) checkAudit(ctx context.Context, in Verdict) error {
	if !c.a.BlindLocked {
		return refuse("blind_tests_first", "submit your blind tests first")
	}
	if open, err := c.running(ctx); err != nil {
		return err
	} else if open {
		return refuse("tests_running", "your tests are still running; try again shortly")
	}
	for _, o := range in.Objections {
		if strings.TrimSpace(o) == "" {
			return refuse("bad_arguments", "an objection cannot be empty")
		}
		if e := tooLong("an objection", o, objectionWords); e != nil {
			return e
		}
	}
	waiting, err := c.openObjections(ctx)
	if err != nil {
		return err
	}
	for _, cl := range in.Closes {
		i := slices.IndexFunc(waiting, func(o Objection) bool { return o.ID == cl.Objection })
		if i < 0 {
			return refuse("bad_arguments", "there is no open objection %d", cl.Objection)
		}
		if strings.TrimSpace(cl.Evidence) == "" {
			return refuse("bad_arguments", "closing objection %d needs evidence", cl.Objection)
		}
		waiting = slices.Delete(waiting, i, i+1)
	}
	if !in.Pass {
		own, err := c.ownTests(ctx, c.a.ID)
		if err == nil && len(in.Objections) == 0 && !slices.ContainsFunc(own, func(t OwnTest) bool { return t.Usable && !t.Passed }) {
			return refuse("bad_arguments", "failing a result needs an objection, or a test of your own that it fails")
		}
		return err
	}
	if len(in.Objections) > 0 {
		return refuse("bad_arguments", "a result cannot pass with a new objection")
	}
	if len(waiting) > 0 {
		return refuse("objection_open", "objection %d is still open; close it with evidence or fail the result", waiting[0].ID)
	}
	tested, all, err := c.tested(ctx)
	if err != nil {
		return err
	}
	covered := map[int]bool{}
	for _, e := range in.Evidence {
		if !slices.Contains(all, e.Requirement) {
			return refuse("bad_arguments", "there is no requirement %d", e.Requirement)
		}
		if !slices.Contains(tested, e.Requirement) {
			covered[e.Requirement] = strings.TrimSpace(e.Judgement) != ""
			continue
		}
		for _, id := range e.Tests {
			good, err := store.Proves(c.tx, c.p.ID, c.p.ResultID, id, e.Requirement, c.a.ID)
			if err != nil {
				return err
			}
			if !good {
				return refuse("bad_evidence", "test %d does not prove requirement %d: it must be a usable test of that requirement that passed on this result", id, e.Requirement)
			}
			covered[e.Requirement] = true
		}
	}
	if r := missing(all, covered); r != 0 {
		return refuse("not_covered", "the verdict gives no evidence for requirement %d", r)
	}
	return nil
}
