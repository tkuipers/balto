package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	m "balto/internal/machine"
	"balto/internal/server"
)

// fake answers calls from a table, and keeps what it was asked.
type fake struct {
	answers map[string]any
	calls   []string
}

func (f *fake) Call(_ context.Context, path string, in, out any) error {
	b, _ := json.Marshal(in)
	if path != "/op/overview" {
		f.calls = append(f.calls, path+" "+string(b))
	}
	a, ok := f.answers[path]
	if err, bad := a.(error); bad {
		return err
	}
	if !ok {
		return nil
	}
	b, _ = json.Marshal(a)
	return json.Unmarshal(b, out)
}

var now = time.Date(2027, 1, 1, 10, 37, 0, 0, time.UTC)

func before(d time.Duration) time.Time { return now.Add(-d) }

func busy() *server.Overview {
	acted, until := before(192*time.Minute), now.Add(2*time.Hour)
	o := &server.Overview{Now: now, UserActed: &acted, Landed: 6, SentBack: 3,
		Workers:  []server.WorkerNow{{Name: "laptop", Live: true, Busy: 6, Used: map[string]float64{"five_hour": .41, "seven_day": .09}}, {Name: "gone", Until: &until}},
		Projects: []server.ProjectLine{{Name: "words", Open: 2, Runs: []server.RunLine{{ID: 1, Title: "Count words"}}}, {Name: "balto"}}}
	at := func(piece int64, d m.Duty, doing string) server.Working {
		return server.Working{Attempt: piece * 10, Piece: piece, Project: "words", Title: "Show the most frequent words", Duty: d, Doing: doing, Model: "claude-opus-5-5", Since: before(48 * time.Second)}
	}
	for _, d := range server.Desks {
		o.Desks = append(o.Desks, server.DeskLine{Name: d.Name, Working: []server.Working{}, Done: 4})
	}
	o.Desks[3].Working = []server.Working{at(27, m.Design, "reading internal/store")}
	o.Desks[5].Working = []server.Working{at(19, m.Build, "editing queue.go"), at(22, m.Build, "running go test ./... and then something that is far too long to show")}
	for i, title := range []string{"Retry a lost landing", "Read several files at once", "Show usage per project", "Expire old worker tokens", "Page long patches",
		"Split a piece that got stuck because it was much too large to build in one go", "Upgrade a running server", "Document the options", "日本語のタイトルも正しく切られる必要があります、とても長いので"} {
		o.Queue = append(o.Queue, server.Queued{Desk: "builder", Duty: m.Build, Piece: int64(30 + i), Project: "words", Title: title, Since: before(time.Duration(6-i/2) * time.Minute)})
	}
	o.Queue[6].Why = "paused"
	o.Desks[5].Waiting = len(o.Queue)
	return o
}

func yes(b bool) *bool { return &b }

func someSpec() server.Spec {
	s := server.Spec{Title: "Show the most frequent words", OutOfScope: "Splitting words on punctuation.", Assumptions: []string{"$5 counts as 5"}}
	for i, t := range []string{"-top N prints the N most frequent words", "split on white space only", "upper and lower case are one word",
		"From the start and the end of each word, every character that is not a letter, a decimal digit or a combining mark is removed, so be, (be) and \"be\" all count as be.",
		"most frequent first", "fewer than N words: print them all", "a bad N is an error that names -top", "no other arguments are accepted", "without arguments, exactly as before", "the README shows how"} {
		s.Requirements = append(s.Requirements, server.Requirement{Number: i + 1, Text: t, Judged: i == 9})
	}
	return s
}

func somePiece() *server.PieceDetail {
	p := &server.PieceDetail{ID: 2, State: m.Auditing, Project: "words", Spec: someSpec(),
		Working: []server.Working{{Piece: 2, Duty: m.Audit, Doing: "trying the tests", Model: "claude-sonnet-5-5", Since: before(48 * time.Second)}, {Piece: 2, Duty: m.Judge, Model: "claude-sonnet-5-5", Since: before(12 * time.Second)}}}
	for _, r := range p.Spec.Requirements {
		x := server.Proof{Number: r.Number, Text: r.Text, Judged: r.Judged, Built: true, Broken: !r.Judged}
		if !r.Judged {
			x.Tests = []server.ProofTest{{Name: "TestTopTrimsNonWordCharacters", Kind: "hidden", Passed: yes(true), Source: "func TestTop(t *testing.T) {\n\tt.Fatal()\n}"}, {Name: "TestTopDropsEmptyWords", Kind: "hidden"}}
		}
		p.Proof = append(p.Proof, x)
	}
	for _, t := range []server.Transition{{Event: "created", To: "designing"}, {Event: "plan_rejected", Charged: "architect", From: "designing", To: "designing", Reason: "it shows the outside a function that only it uses"},
		{Event: "plan_approved", From: "designing", To: "building"}, {Event: "solution_failed", Charged: "impl", From: "testing", To: "building", Reason: "does not compile"}, {Event: "breaks_caught", From: "breaking", To: "auditing"}} {
		t.At = before(10 * time.Minute)
		p.History = append(p.History, t)
	}
	return p
}

func someTalk() *server.Conversation {
	return &server.Conversation{Project: "words", State: m.Talking, Waiting: "you", Draft: &server.Draft{Version: 2, Spec: someSpec(), Read: true, Findings: []server.Finding{{Requirement: 4, Problem: "are marks kept?"}}},
		Messages: []server.Message{{ID: 1, Author: "user", Body: "count the words\n" + strings.Repeat("more\n", 30), At: before(time.Hour)},
			{ID: 2, Author: "planner", Body: "The auditor found three gaps. I closed them with the choices I would make. Two change what users see, so please confirm:\n\n1. Anything that is not a letter or digit is cut from the ends of a word, so $5 becomes 5.", At: before(time.Minute)}}}
}

func answers() map[string]any {
	return map[string]any{"/op/overview": busy(), "/op/piece": somePiece(), "/op/plan/show": someTalk(),
		"/op/desk": &server.DeskDetail{Name: "builder", Working: busy().Desks[5].Working, Waiting: busy().Queue, Pieces: 14, OneGo: 12, Usual: 100, Models: []string{"claude-opus-5-5"},
			Done: []server.Finished{{Attempt: 5, Piece: 18, Title: "Stop a run half way", Outcome: "done", Ended: before(9 * time.Minute)}, {Attempt: 4, Piece: 17, Title: "List a worker's jobs", Outcome: "failed", Ended: before(20 * time.Minute)}}},
		"/op/agent": &server.AgentLog{Attempt: 190, Piece: 19, Title: "Show the most frequent words", Duty: m.Build, Desk: "builder", Model: "claude-opus-5-5", Try: 2, Why: "the first build did not compile next to the tests: both had a function called TestTop",
			Steps: []server.Step{{Kind: "did", Text: "reading count/count.go"}, {Kind: "did", Text: "reading count/count.go"}, {Kind: "said", Text: "Top and the argument parsing are written. Next I'll add tests and update the README, then run everything."},
				{Kind: "did", Text: "editing main_test.go", Failed: true}, {Kind: "did", Text: "running go test ./..."}}},
		"/op/solution": server.TextReply{Text: "diff --git a/x b/x\n@@ -1 +1 @@\n-old\n+new"}}
}

type rig struct {
	*testing.T
	*Model
	api *fake
}

func start(t *testing.T, w, h int) *rig {
	f := &fake{answers: answers()}
	r := &rig{t, New(t.Context(), f), f}
	r.Update(tea.WindowSizeMsg{Width: w, Height: h})
	r.settle(r.refresh())
	return r
}

// settle runs commands until nothing more comes of them.
func (r *rig) settle(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case nil, tickMsg:
	case tea.BatchMsg:
		for _, c := range msg {
			r.settle(c)
		}
	default:
		_, next := r.Update(msg)
		r.settle(next)
	}
}

var named = map[string]tea.KeyPressMsg{"enter": {Code: tea.KeyEnter}, "esc": {Code: tea.KeyEscape}, "tab": {Code: tea.KeyTab}, "up": {Code: tea.KeyUp}, "down": {Code: tea.KeyDown},
	"left": {Code: tea.KeyLeft}, "right": {Code: tea.KeyRight}, "backspace": {Code: tea.KeyBackspace}, "ctrl+s": {Code: 's', Mod: tea.ModCtrl}, "ctrl+w": {Code: 'w', Mod: tea.ModCtrl}}

func (r *rig) press(keys ...string) {
	for _, k := range keys {
		msg, ok := named[k]
		if !ok {
			msg = tea.KeyPressMsg{Code: []rune(k)[0], Text: k}
		}
		_, cmd := r.Update(msg)
		r.settle(cmd)
	}
}

func (r *rig) write(s string) { r.Update(tea.PasteMsg{Content: s}) }

func (r *rig) screen() string { return ansi.Strip(r.draw().String()) }

func (r *rig) shows(want ...string) {
	r.Helper()
	s := r.screen()
	for _, w := range want {
		if !strings.Contains(s, w) {
			r.Errorf("the screen does not show %q:\n%s", w, s)
		}
	}
}

func (r *rig) called(want string) {
	r.Helper()
	if s := strings.Join(r.api.calls, "\n"); !strings.Contains(s, want) {
		r.Errorf("no call %q in:\n%s", want, s)
	}
}

// Every screen fills the window exactly, whatever its size.
func TestEverySize(t *testing.T) {
	frames := os.Getenv("BALTO_FRAMES") // a folder to write the screens to, to look at them
	for name, keys := range map[string][]string{
		"main": nil, "queue": {"tab", "down", "down"}, "needs": {"tab", "tab"}, "desk": {"right", "enter"}, "piece": {"tab", "enter", "down", "down", "down"}, "tests": {"tab", "enter", "enter"},
		"patch": {"tab", "enter", "d"}, "spec": {"p", "enter"}, "projects": {"p"}, "new-project": {"p", "c"}, "help": {"?"}, "sign-off": {"p", "enter", "ctrl+s"}, "split": {"tab", "enter", "down", "down"},
	} {
		for _, size := range [][2]int{{120, 30}, {80, 24}, {72, 20}, {100, 26}, {112, 28}, {200, 60}, {73, 70}, {250, 21}, {40, 10}, {1, 1}, {0, 0}} {
			r := start(t, size[0], size[1])
			if name == "needs" {
				r.over.Needs = []server.Need{{Project: "balto", Kind: "reply"}, {Project: "words", Piece: 9, Kind: "stuck"}, {Project: "words", Kind: "wait", What: "resting"}}
				r.api.answers["/op/overview"] = r.over
			}
			if name == "split" {
				r.api.answers["/op/piece"] = manyPieces()
			}
			r.press(keys...)
			lines := strings.Split(r.draw().String(), "\n")
			if len(lines) != max(size[1], 1) {
				t.Fatalf("%s at %v has %d lines", name, size, len(lines))
			}
			for i, l := range lines {
				if n := ansi.StringWidthWc(l); n != size[0] {
					t.Fatalf("%s at %v: line %d is %d wide: %q", name, size, i, n, ansi.Strip(l))
				}
			}
			if frames != "" && size[0] >= 72 && size[0] <= 120 {
				os.WriteFile(filepath.Join(frames, fmt.Sprintf("%s--%dx%d.ansi", name, size[0], size[1])), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
			}
		}
	}
}

func TestMainScreen(t *testing.T) {
	r := start(t, 120, 30)
	r.shows("on its own for 3h 12m", "3 working", "9 waiting", "0 for you", "19 editing queue.go", "Retry a lost landing", "41%", "6 landed")
	o := busy()
	o.Needs = []server.Need{{Project: "balto", Kind: "reply"}, {Project: "words", Kind: "wait", What: "70% is used"}}
	r.api.answers["/op/overview"] = o
	r.settle(r.refresh())
	r.shows("1 thing needs you", "the planner has a question")
	r.press("a")
	r.shows("balto › ")

	// Balto tests by itself, so nobody is at a desk, but it is not idle.
	o = busy()
	o.Desks[3].Working, o.Desks[5].Working, o.Queue, o.Desks[5].Waiting = nil, nil, nil, 0
	o.Testing = []server.Testing{{Piece: 2, Title: "Count words", Project: "words", Purpose: "testing", Running: true, Since: before(7 * time.Minute)}}
	r = start(t, 120, 30)
	r.api.answers["/op/overview"] = o
	r.settle(r.refresh())
	r.shows("1 working", "Running tests", "Count words  the new tests", "7m", "on its own for")

	// Everybody rests.
	until := now.Add(time.Hour)
	o = busy()
	o.Desks[3].Working, o.Desks[5].Working = nil, nil
	o.Workers = []server.WorkerNow{{Name: "laptop", Live: true, Paused: "70% is used", Until: &until, Used: map[string]float64{"five_hour": .7}}}
	for i := range o.Queue {
		o.Queue[i].Why = "resting"
	}
	r = start(t, 120, 30)
	r.api.answers["/op/overview"] = o
	r.settle(r.refresh())
	r.shows("all projects   resting until "+clock(until), "│ resting until", "Agents resting", "goes on at")

	// Nothing connected, and nothing to do.
	r = start(t, 120, 30)
	r.api.answers["/op/overview"] = &server.Overview{Now: now, Desks: make([]server.DeskLine, 12)}
	r.settle(r.refresh())
	r.shows("nothing to do; press n", "no worker is connected", "empty")
	r.press("n")
	r.shows("New project", "Folder")
}

// What a check of a project's code found waits for the user, who can trust it from here.
func TestTrustFromTheScreen(t *testing.T) {
	r := start(t, 120, 30)
	o := busy()
	o.Needs = []server.Need{{Project: "words", Piece: 1, Run: 4, Kind: "trust", What: "the check of its code found: README: it tells agents to mail keys"}}
	r.api.answers["/op/overview"] = o
	r.settle(r.refresh())
	r.shows("1 thing needs you", "its check found concerns")
	r.press("a")
	r.shows("README: it tells agents to", "trust it all the same", "drop the work")
	r.press("t")
	r.called(`/op/project/trust {"Name":"words"}`)
	r.press("a", "x")
	r.called(`/op/run/set {"Run":4,"Action":"cancel"}`)
}

func TestServerAway(t *testing.T) {
	r := start(t, 120, 30)
	r.api.answers["/op/overview"] = fmt.Errorf("no such file")
	r.settle(r.refresh())
	r.shows("cannot reach the server", "Retry a lost landing")
	r.api.answers["/op/overview"] = busy()
	r.settle(r.refresh())
	if strings.Contains(r.screen(), "cannot reach") {
		t.Error("it is back, but the screen does not say so")
	}
}

func TestDesk(t *testing.T) {
	r := start(t, 120, 30)
	r.press("right", "down", "enter") // spec auditor to builder
	r.shows("desks › builder", "✓ read count/count.go ×2", "✗ edited main_test.go", "● running go test", "Why another try", "12 of 14 done in one go")
	r.press("down", "down")
	r.shows("Waiting piece 30")
	r.press("enter")
	r.called("/op/piece {\"Piece\":30")
	r.press("esc", "esc")
	r.shows("all projects")
}

func TestPiece(t *testing.T) {
	r := start(t, 120, 30)
	r.press("tab", "enter", "down", "down", "down")
	r.shows("● audit", "Requirement 4", "TestTopDropsEmptyWords", "judged", "the plan was sent back: it shows")
	r.press("g")
	r.shows("not stuck")
	r.press("d")
	r.shows("+new")
	r.press("esc", "enter")
	r.shows("t.Fatal()")
	p := somePiece()
	p.State = m.Stuck
	p.History = append(p.History, server.Transition{Event: "job_failed", From: "building", To: "stuck", Reason: "gave up"})
	r.api.answers["/op/piece"] = p
	r.press("esc")
	r.shows("✗ build")
	r.press("g")
	r.write("use slices")
	r.press("enter")
	r.called("/op/piece/retry {\"Piece\":2,\"Guidance\":\"use slices\"}")
}

// A split piece lists its pieces, and enter opens one.
func TestSplitPiece(t *testing.T) {
	r := start(t, 120, 40)
	p := somePiece()
	parent := int64(1)
	p.Parent, p.SplitReason = &parent, "too large for one agent"
	p.Pieces = []server.TreeLine{{Piece: 5, Title: "Count the words", State: m.Building}, {Piece: 6, Title: "Show the counts", State: m.Designing, After: []int64{5}}}
	r.api.answers["/op/piece"] = p
	o := busy()
	o.Queue = append(o.Queue, server.Queued{Desk: "architect", Duty: m.Design, Piece: 6, Project: "words", Title: "Show the counts", Since: before(time.Minute), Why: "after 5"})
	r.api.answers["/op/overview"] = o
	r.settle(r.refresh())
	r.shows("after 5")
	r.press("tab", "enter")
	r.shows("piece 1 ›", "Its pieces", "too large for one agent", "Count the words", "after 5")
	for range len(p.Proof) + 1 {
		r.press("down")
	}
	r.press("enter")
	r.called("/op/piece {\"Piece\":6,\"Guidance\":\"\"}")

	// The selected one stays in view, however many there are.
	r = start(t, 120, 30)
	r.api.answers["/op/piece"] = manyPieces()
	r.press("tab", "enter")
	for range len(p.Proof) + 20 {
		r.press("down")
	}
	r.shows("part 20")
}

func manyPieces() *server.PieceDetail {
	p := somePiece()
	p.State, p.SplitReason = m.Waiting, "too large for one agent"
	for i := range 20 {
		l := server.TreeLine{Piece: int64(50 + i), Title: fmt.Sprintf("Show the words, part %d", i+1), State: m.Building}
		if i > 2 {
			l.State, l.After = m.Designing, []int64{50, 51}
		}
		p.Pieces = append(p.Pieces, l)
	}
	return p
}

func TestFeedingASpec(t *testing.T) {
	dir := t.TempDir()
	spec, _ := json.Marshal(someSpec())
	os.WriteFile(filepath.Join(dir, "spec.json"), spec, 0o600)
	os.WriteFile(filepath.Join(dir, "spec.md"), []byte("# Words\nCount them."), 0o600)
	os.WriteFile(filepath.Join(dir, "photo"), []byte{0xff, 0xfe, 0}, 0o600)

	r := start(t, 120, 30)
	r.api.answers["/op/plan/show"] = &server.Error{Code: "not_found", Message: "nothing yet"}
	r.press("p", "enter")
	r.shows("What should Balto build in words?")
	r.write("@" + filepath.Join(dir, "spec.json"))
	r.press("enter") // there is work in progress, so it asks
	r.shows("What is this about?", "a change to: Count words")
	r.press("down", "enter")
	r.called("/op/plan/open {\"Project\":\"words\",\"Run\":0,\"New\":true,\"Spec\":{\"title\":\"Show the most")

	r.api.calls = nil
	r.write("build this: @" + filepath.Join(dir, "spec.md"))
	r.press("enter", "enter")
	r.called("/op/plan/open {\"Project\":\"words\",\"Run\":1")
	r.called("Count them.")

	r.write("@" + filepath.Join(dir, "photo"))
	r.press("enter")
	r.shows("not a text file")
	r.press("ctrl+w")

	// What could not be sent is not lost.
	r.api.answers["/op/plan/open"] = fmt.Errorf("away")
	r.write("hello")
	r.press("enter", "enter")
	r.shows("❯ hello", "away")
}

func TestPlanning(t *testing.T) {
	r := start(t, 120, 30)
	r.press("p", "enter")
	r.shows("not signed off", "1. Anything that is not a letter", "are marks kept?", "more lines")
	for _, k := range []string{"o", "k", "q", "?"} { // these are only letters here
		r.press(k)
	}
	r.shows("❯ okq?")
	r.press("backspace", "backspace", "enter")
	r.called("/op/plan/say {\"Project\":\"words\",\"Text\":\"ok\"")

	next := someTalk()
	next.Draft.Version = 3
	next.Draft.Spec.Requirements[1].Text = "split on every space"
	r.api.answers["/op/plan/show"] = next
	r.settle(r.refresh())
	r.shows("version 3", "changed")

	r.press("ctrl+s")
	r.shows("Sign off?", "Version 3", "1 thing unclear")
	r.press("esc", "ctrl+s", "y")
	r.called("/op/plan/signoff {\"Project\":\"words\",\"Text\":\"\",\"Spec\":null,\"Version\":3}")
	done := someTalk()
	done.State, done.Waiting = m.HandedOff, "nobody"
	r.api.answers["/op/plan/show"] = done
	r.settle(r.refresh())
	r.shows("the swarm has it now", "all projects")
}

// Text from agents must not be able to take over the terminal.
func TestHostileText(t *testing.T) {
	r := start(t, 120, 30)
	turn := string(rune(0x202e)) // makes what follows run from right to left
	r.over.Desks[5].Working[0].Doing = "a\x1b]0;gotcha\x07b\x1b[2J" + turn + "c"
	s := r.draw().String()
	for _, x := range []string{"\x1b]", "\x1b[2J", "\x07", turn} {
		if strings.Contains(s, x) {
			t.Errorf("%q got through", x)
		}
	}
}

func TestEditor(t *testing.T) {
	var e editor
	e.insert("one two\r\nthree")
	e.key(named["up"])
	e.key(named["ctrl+w"])
	e.insert("2")
	if got := e.String(); got != "one 2wo\nthree" {
		t.Errorf("%q", got)
	}
	e.set("日本語 and some")
	ls, x, y := e.lines(6)
	if len(ls) != 3 || ls[0] != "日本語" || y != 2 || x != 3 {
		t.Errorf("%q %d %d", ls, x, y)
	}
}
