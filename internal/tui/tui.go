// Package tui is Balto's screen: the swarm at a glance, and the details behind it.
package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	m "balto/internal/machine"
	"balto/internal/server"
)

// Caller makes the operator's calls. client.Client is one.
type Caller interface {
	Call(ctx context.Context, path string, in, out any) error
}

type screen int

const (
	mainScreen screen = iota
	deskScreen
	pieceScreen
	specScreen
	readScreen // a long text, such as a patch
)

// What the main screen's keys act on.
const (
	onDesks = iota
	onQueue
	onNeeds
)

// place is a screen and what it is about, to go back to.
type place struct {
	screen  screen
	desk    string
	piece   int64
	project string
}

// dialog is a box over the screen. While it is open it gets every key.
type dialog struct {
	title  string
	body   []row
	items  []string // to choose from
	at     int
	labels []string // of the fields to fill in
	fields []editor
	verb   string // what enter does
	done   func(d *dialog) tea.Cmd
	keys   map[string]func() tea.Cmd // more keys, each with a hint
	hints  []run
	bad    string
}

type Model struct {
	api    Caller
	ctx    context.Context
	w, h   int
	place  place
	back   []place
	dialog *dialog
	busy   map[string]bool // calls on their way, so that slow ones do not pile up

	over   *server.Overview
	lost   string // why the server cannot be reached
	said   string // the message line
	saidAt time.Time
	saidOK bool

	focus, desk, queued, need int

	deskNow *server.DeskDetail
	picked  int
	log     *server.AgentLog
	up      int // how far the log, conversation or text is scrolled up or down

	piece *server.PieceDetail
	req   int

	talk    *server.Conversation
	none    bool // nothing has been planned for this project yet
	input   editor
	seen    *server.Spec // the spec when the user last said something
	target  int64        // the run in progress to change
	fresh   bool         // this is not about a run in progress
	onSpec  bool         // the keys scroll the spec
	specUp  int
	waiting bool // signed off here, and not handed over yet

	reading     string
	readingRows []row
}

func New(ctx context.Context, api Caller) *Model {
	return &Model{api: api, ctx: ctx, busy: map[string]bool{}}
}

// Run shows the screen until the user leaves.
func Run(ctx context.Context, api Caller) error {
	_, err := tea.NewProgram(New(ctx, api), tea.WithContext(ctx)).Run()
	if errors.Is(err, tea.ErrInterrupted) || (errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil) {
		return nil
	}
	return err
}

type (
	tickMsg  time.Time
	replyMsg struct {
		key string // which call this answers
		at  place
		err error
		use func()
	}
	doneMsg struct {
		err  error
		said string
		then func() tea.Cmd
	}
)

func tick() tea.Cmd { return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) }) }

func (x *Model) Init() tea.Cmd { return tea.Batch(x.refresh(), tick()) }

// fetch asks for something to show. The answer is dropped if the user has moved on.
func fetch[R any](x *Model, key, path string, in any, use func(*R)) tea.Cmd {
	if x.busy[key] {
		return nil
	}
	x.busy[key] = true
	at := x.place
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(x.ctx, 10*time.Second)
		defer cancel()
		out := new(R)
		err := x.api.Call(ctx, path, in, out)
		return replyMsg{key, at, err, func() { use(out) }}
	}
}

// act does something, and then says so.
func (x *Model) act(said string, then func() tea.Cmd, do func(ctx context.Context) error) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(x.ctx, time.Minute)
		defer cancel()
		return doneMsg{do(ctx), said, then}
	}
}

func (x *Model) refresh() tea.Cmd {
	cmds := []tea.Cmd{fetch(x, "overview", "/op/overview", server.Empty{}, func(o *server.Overview) { x.over = o })}
	switch x.place.screen {
	case deskScreen:
		cmds = append(cmds, fetch(x, "desk "+x.place.desk, "/op/desk", server.NameRequest{Name: x.place.desk}, func(d *server.DeskDetail) {
			x.deskNow = d
			x.picked = max(0, min(x.picked, len(x.deskJobs())-1))
		}))
		cmds = append(cmds, x.fetchLog())
	case pieceScreen:
		cmds = append(cmds, fetch(x, fmt.Sprint("piece ", x.place.piece), "/op/piece", server.PieceRequest{Piece: x.place.piece}, func(d *server.PieceDetail) { x.piece = d }))
	case specScreen:
		cmds = append(cmds, fetch(x, "talk "+x.place.project, "/op/plan/show", server.NameRequest{Name: x.place.project}, x.heard))
	}
	return tea.Batch(cmds...)
}

// fetchLog asks what the selected agent has done.
func (x *Model) fetchLog() tea.Cmd {
	j := x.deskJob()
	if j == nil || j.attempt == 0 {
		return nil
	}
	return fetch(x, fmt.Sprint("agent ", j.attempt), "/op/agent", server.AttemptRequest{Attempt: j.attempt}, func(l *server.AgentLog) {
		if now := x.deskJob(); now != nil && now.attempt == l.Attempt {
			x.log = l
		}
	})
}

// heard takes in the conversation as it is now.
func (x *Model) heard(c *server.Conversation) {
	if x.talk != nil && x.talk.Piece != c.Piece {
		x.seen = nil // another conversation, with a spec of its own
	}
	x.talk, x.none = c, false
	if x.seen == nil && c.Draft != nil {
		x.remember()
	}
	if x.waiting && c.State == m.HandedOff {
		x.waiting = false
		x.tell(true, "the swarm has it now")
		x.place, x.back = place{}, nil
	}
}

// remember notes the spec as it is, to mark later what has changed.
func (x *Model) remember() {
	if x.talk != nil && x.talk.Draft != nil {
		s := x.talk.Draft.Spec
		x.seen = &s
	}
}

func (x *Model) tell(ok bool, format string, args ...any) {
	x.said, x.saidOK, x.saidAt = fmt.Sprintf(format, args...), ok, time.Now()
}

func (x *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		x.w, x.h = msg.Width, msg.Height
	case tickMsg:
		if x.said != "" && time.Since(x.saidAt) > 12*time.Second {
			x.said = ""
		}
		return x, tea.Batch(x.refresh(), tick())
	case replyMsg:
		delete(x.busy, msg.key)
		var refused *server.Error
		switch {
		case msg.err != nil && errors.As(msg.err, &refused):
			x.lost = ""
			if msg.at != x.place || msg.key == "overview" {
				break
			}
			if x.place.screen == specScreen && refused.Code == "not_found" {
				x.talk, x.none = nil, true
				break
			}
			x.tell(false, "%s", refused.Message)
		case msg.err != nil:
			x.lost = msg.err.Error()
		default:
			x.lost = ""
			if msg.key == "overview" || msg.at == x.place {
				msg.use()
				if x.place.screen == deskScreen && strings.HasPrefix(msg.key, "desk ") && x.log == nil {
					return x, x.fetchLog()
				}
			}
		}
	case doneMsg:
		if msg.err != nil {
			var back *unsent
			if errors.As(msg.err, &back) && back.at == x.place && len(x.input.text) == 0 {
				x.input = back.typed
			}
			x.waiting = false
			x.tell(false, "%s", msg.err)
			return x, x.refresh()
		}
		if msg.said != "" {
			x.tell(true, "%s", msg.said)
		}
		if msg.then != nil {
			return x, tea.Batch(msg.then(), x.refresh())
		}
		return x, x.refresh()
	case tea.PasteMsg:
		if e := x.typing(); e != nil {
			e.insert(msg.Content)
		}
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			return x, tea.Quit
		}
		if x.dialog != nil {
			return x, x.dialogKey(msg)
		}
		return x, x.key(msg)
	}
	return x, nil
}

// typing is the field that text goes to, if there is one.
func (x *Model) typing() *editor {
	if d := x.dialog; d != nil {
		if len(d.fields) > 0 {
			return &d.fields[d.at]
		}
		return nil
	}
	if x.place.screen == specScreen {
		return &x.input
	}
	return nil
}

func (x *Model) open(p place) tea.Cmd {
	if p == x.place {
		return nil
	}
	x.back = append(x.back, x.place)
	return x.show(p)
}

func (x *Model) show(p place) tea.Cmd {
	old := x.place
	x.place, x.up, x.specUp, x.onSpec = p, 0, 0, false
	switch p.screen {
	case deskScreen:
		if x.deskNow == nil || x.deskNow.Name != p.desk {
			x.deskNow, x.log, x.picked = nil, nil, 0
		}
	case pieceScreen:
		if x.piece == nil || x.piece.ID != p.piece {
			x.piece, x.req = nil, 0
		}
	case specScreen:
		if old.project != p.project || x.talk == nil || x.talk.Project != p.project {
			x.talk, x.none, x.seen, x.waiting, x.target, x.fresh, x.input = nil, false, nil, false, 0, false, editor{}
		}
	}
	return x.refresh()
}

func (x *Model) goBack() tea.Cmd {
	if len(x.back) == 0 {
		return nil
	}
	p := x.back[len(x.back)-1]
	x.back = x.back[:len(x.back)-1]
	return x.show(p)
}

func move(at *int, by, n int) { *at = max(0, min(*at+by, n-1)) }

func (x *Model) key(k tea.KeyPressMsg) tea.Cmd {
	if x.place.screen == specScreen {
		return x.specKey(k)
	}
	s := k.String()
	switch s {
	case "q":
		return tea.Quit
	case "?":
		x.dialog = help()
		return nil
	case "esc":
		return x.goBack()
	}
	switch x.place.screen {
	case mainScreen:
		return x.mainKey(s)
	case deskScreen:
		jobs := x.deskJobs()
		old := x.picked
		switch s {
		case "up", "k":
			move(&x.picked, -1, len(jobs))
		case "down", "j":
			move(&x.picked, 1, len(jobs))
		case "pgup":
			x.up += x.h / 2
		case "pgdown":
			x.up = max(0, x.up-x.h/2)
		case "f", "end":
			x.up = 0
		case "enter":
			if j := x.deskJob(); j != nil {
				return x.openPiece(j.piece, j.project, j.duty)
			}
		}
		if x.picked != old {
			x.log, x.up = nil, 0
			return x.refresh()
		}
	case pieceScreen:
		return x.pieceKey(s)
	case readScreen:
		switch s {
		case "up", "k":
			x.up--
		case "down", "j":
			x.up++
		case "pgup":
			x.up -= x.h - 5
		case "pgdown", "space":
			x.up += x.h - 5
		case "home", "g":
			x.up = 0
		case "end", "G":
			x.up = len(x.readingRows)
		}
		x.up = max(0, min(x.up, len(x.readingRows)-(x.h-4)))
	}
	return nil
}

// openPiece shows a piece, or the conversation if it is one.
func (x *Model) openPiece(piece int64, project string, d m.Duty) tea.Cmd {
	switch d {
	case m.Plan, m.CheckSpec, m.Analyse, m.CheckChanges:
		return x.open(place{screen: specScreen, project: project})
	}
	return x.open(place{screen: pieceScreen, piece: piece})
}

func (x *Model) mainKey(s string) tea.Cmd {
	if x.over == nil {
		return nil
	}
	cols := x.deskColumns()
	needs := x.needs()
	switch s {
	case "tab":
		x.focus = (x.focus + 1) % 3
	case "shift+tab":
		x.focus = (x.focus + 2) % 3
	case "n":
		return x.newSpec()
	case "p":
		x.projects()
	case "a":
		if len(needs) > 0 {
			return x.answer(needs[min(x.need, len(needs)-1)])
		}
		x.tell(true, "nothing needs you")
	case "left", "h":
		if x.focus == onDesks {
			move(&x.desk, -1, len(x.over.Desks))
		}
	case "right", "l":
		if x.focus == onDesks {
			move(&x.desk, 1, len(x.over.Desks))
		}
	case "up", "k", "down", "j":
		by := 1
		if s == "up" || s == "k" {
			by = -1
		}
		switch x.focus {
		case onDesks:
			if to := x.desk + by*cols; to >= 0 && to < len(x.over.Desks) {
				x.desk = to
			}
		case onQueue:
			move(&x.queued, by, len(x.over.Queue))
		case onNeeds:
			move(&x.need, by, len(needs))
		}
	case "enter":
		switch x.focus {
		case onDesks:
			return x.open(place{screen: deskScreen, desk: x.over.Desks[x.desk].Name})
		case onQueue:
			if x.queued < len(x.over.Queue) {
				q := x.over.Queue[x.queued]
				return x.openPiece(q.Piece, q.Project, q.Duty)
			}
		case onNeeds:
			if x.need < len(needs) {
				return x.answer(needs[x.need])
			}
		}
	}
	return nil
}

// needs lists what waits for the user. What goes on by itself is left out.
func (x *Model) needs() (out []server.Need) {
	if x.over != nil {
		for _, n := range x.over.Needs {
			if n.Kind != "wait" {
				out = append(out, n)
			}
		}
	}
	return
}

func (x *Model) answer(n server.Need) tea.Cmd {
	switch n.Kind {
	case "reply", "signoff":
		return x.open(place{screen: specScreen, project: n.Project})
	case "stuck":
		for _, p := range x.over.Projects {
			if p.Name == n.Project && p.Planning == string(m.Stuck) {
				return x.open(place{screen: specScreen, project: n.Project})
			}
		}
		return x.open(place{screen: pieceScreen, piece: n.Piece})
	}
	d := &dialog{title: n.Project, body: append(append(wrapped(n.What, 56, text), row{}), wrapped(n.Do, 56, muted)...)}
	if n.Kind == "trust" {
		d.body = append(append(wrapped(n.What, 56, text), row{}), wrapped("Nothing of the project is run, and no agent reads it, until you decide.", 56, muted)...)
		d.hints = []run{{"t", accent}, {" trust it all the same  ", muted}, {"x", accent}, {" drop the work  ", muted}}
		d.keys = map[string]func() tea.Cmd{
			"t": func() tea.Cmd {
				return x.act("it is trusted, and work goes on", nil, func(ctx context.Context) error {
					return x.api.Call(ctx, "/op/project/trust", server.NameRequest{Name: n.Project}, &server.Empty{})
				})
			},
			"x": func() tea.Cmd {
				return x.act("the work is dropped", nil, func(ctx context.Context) error {
					return x.api.Call(ctx, "/op/run/set", server.RunRequest{Run: n.Run, Action: "cancel"}, &server.Empty{})
				})
			},
		}
	}
	if n.Kind == "limit" {
		d.body = wrapped(n.What+". This keeps work that never ends from using up your plan.", 56, text)
		d.hints = []run{{"y", accent}, {" allow 20 more  ", muted}}
		d.keys = map[string]func() tea.Cmd{"y": func() tea.Cmd {
			return x.act("it goes on", nil, func(ctx context.Context) error {
				return x.api.Call(ctx, "/op/run/allow", server.AllowRequest{Run: n.Run, More: 20}, &server.Empty{})
			})
		}}
	}
	x.dialog = d
	return nil
}

func (x *Model) newSpec() tea.Cmd {
	switch len(x.over.Projects) {
	case 0:
		x.newProject()
		return nil
	case 1:
		return x.open(place{screen: specScreen, project: x.over.Projects[0].Name})
	}
	x.projects()
	return nil
}

// projects lets the user choose a project to plan something for.
func (x *Model) projects() {
	d := &dialog{title: "Projects", verb: "plan something"}
	for _, p := range x.over.Projects {
		d.items = append(d.items, p.Name)
	}
	if len(d.items) == 0 {
		d.body = []row{plain("There are none yet.", text)}
	}
	d.done = func(d *dialog) tea.Cmd { return x.open(place{screen: specScreen, project: d.items[d.at]}) }
	d.hints = []run{{"c", accent}, {" create one  ", muted}}
	d.keys = map[string]func() tea.Cmd{"c": func() tea.Cmd { x.newProject(); return nil }}
	x.dialog = d
}

func (x *Model) newProject() {
	x.dialog = &dialog{title: "New project", labels: []string{"Name", "Folder"}, fields: make([]editor, 2), verb: "create",
		body: wrapped("The folder is a Git repository, in any language. Balto works on a copy, and lands finished work on its main branch.", 56, muted),
		done: func(d *dialog) tea.Cmd {
			q := server.ProjectRequest{Name: strings.TrimSpace(d.fields[0].String()), Repo: strings.TrimSpace(d.fields[1].String()), Trunk: "main"}
			if q.Name == "" || q.Repo == "" {
				d.bad = "both are needed"
				return nil
			}
			if !strings.Contains(q.Repo, "://") && !strings.Contains(q.Repo, "@") {
				full, err := filepath.Abs(home(q.Repo))
				if err != nil {
					d.bad = err.Error()
					return nil
				}
				q.Repo = full
			}
			x.dialog = nil
			return x.act("created "+q.Name, func() tea.Cmd { return x.open(place{screen: specScreen, project: q.Name}) }, func(ctx context.Context) error {
				return x.api.Call(ctx, "/op/project/create", q, &server.IDReply{})
			})
		}}
}

func home(path string) string {
	if rest, ok := strings.CutPrefix(path, "~"); ok && (rest == "" || rest[0] == '/') {
		if h, err := os.UserHomeDir(); err == nil {
			return h + rest
		}
	}
	return path
}

func (x *Model) dialogKey(k tea.KeyPressMsg) tea.Cmd {
	d := x.dialog
	s := k.String()
	if s == "esc" || (len(d.fields) == 0 && (s == "q" || (s == "enter" && d.done == nil))) {
		x.dialog = nil
		return nil
	}
	if f := d.keys[s]; f != nil && len(d.fields) == 0 {
		x.dialog = nil
		return f()
	}
	n := max(len(d.items), len(d.fields))
	switch s {
	case "tab", "down":
		if n > 0 {
			d.at = (d.at + 1) % n
		}
		return nil
	case "shift+tab", "up":
		if n > 0 {
			d.at = (d.at + n - 1) % n
		}
		return nil
	case "enter":
		if d.at < len(d.fields)-1 {
			d.at++
			return nil
		}
		if len(d.fields) == 0 {
			if d.items != nil && len(d.items) == 0 || d.items == nil && d.verb == "plan something" {
				return nil
			}
			x.dialog = nil
		}
		return d.done(d)
	}
	if len(d.fields) > 0 {
		d.bad = ""
		d.fields[d.at].key(k)
	}
	return nil
}

func (x *Model) pieceKey(s string) tea.Cmd {
	p := x.piece
	if p == nil {
		return nil
	}
	switch s {
	case "up", "k":
		move(&x.req, -1, len(p.Proof)+len(p.Pieces))
	case "down", "j":
		move(&x.req, 1, len(p.Proof)+len(p.Pieces))
	case "enter":
		if i := x.req - len(p.Proof); i >= 0 && i < len(p.Pieces) {
			return x.open(place{screen: pieceScreen, piece: p.Pieces[i].Piece})
		}
		if x.req < len(p.Proof) {
			r := p.Proof[x.req]
			rows := append(wrapped(r.Text, max(x.w-6, 20), text), row{})
			for _, t := range r.Tests {
				rows = append(rows, plain(t.Name, strong))
				for _, l := range strings.Split(t.Source, "\n") {
					rows = append(rows, plain(strings.ReplaceAll(l, "\t", "    "), muted))
				}
				rows = append(rows, row{})
			}
			if len(r.Tests) == 0 {
				rows = append(rows, plain(map[bool]string{true: "Two judges read the work to decide this one; it has no tests.", false: "It has no tests yet."}[r.Judged], muted))
			}
			return x.read(fmt.Sprintf("Requirement %d", r.Number), rows)
		}
	case "d":
		return fetch(x, "solution", "/op/solution", server.PieceRequest{Piece: p.ID}, func(t *server.TextReply) {
			x.read("The changes so far", patch(t.Text))
		})
	case "g":
		if p.State != m.Stuck {
			x.tell(true, "this piece is not stuck, so it needs no help")
			return nil
		}
		x.dialog = &dialog{title: "Try again", labels: []string{"Advice"}, fields: make([]editor, 1), verb: "try again",
			body: wrapped("Say what would help, or leave it empty. Every agent that works on this piece will see it.", 56, muted),
			done: func(d *dialog) tea.Cmd {
				advice := strings.TrimSpace(d.fields[0].String())
				x.dialog = nil
				return x.act("it tries again", nil, func(ctx context.Context) error {
					return x.api.Call(ctx, "/op/piece/retry", server.PieceRequest{Piece: p.ID, Guidance: advice}, &server.Empty{})
				})
			}}
	}
	return nil
}

func (x *Model) read(title string, rows []row) tea.Cmd {
	x.reading, x.readingRows = title, rows
	return x.open(place{screen: readScreen, piece: x.place.piece})
}

// patch colours a patch.
func patch(s string) (rows []row) {
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		st := muted
		switch {
		case strings.HasPrefix(l, "diff "), strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
			st = strong
		case strings.HasPrefix(l, "@@"):
			st = blue
		case strings.HasPrefix(l, "+"):
			st = good
		case strings.HasPrefix(l, "-"):
			st = bad
		}
		rows = append(rows, plain(strings.ReplaceAll(l, "\t", "    "), st))
	}
	return
}

func (x *Model) specKey(k tea.KeyPressMsg) tea.Cmd {
	scroll := func(by int) {
		if x.onSpec {
			x.specUp = max(0, x.specUp-by)
		} else {
			x.up = max(0, x.up+by)
		}
	}
	switch k.String() {
	case "esc":
		return x.goBack()
	case "tab":
		x.onSpec = !x.onSpec
	case "pgup":
		scroll(x.h / 2)
	case "pgdown":
		scroll(-x.h / 2)
	case "enter":
		return x.send()
	case "ctrl+s":
		x.signOff()
	case "ctrl+e":
		return x.editSpec()
	case "ctrl+x":
		if x.talking() {
			x.dialog = &dialog{title: "Abandon this spec?", body: wrapped("Nothing will be built from it. Work that is already under way goes on.", 56, text),
				hints: []run{{"y", accent}, {" abandon it  ", muted}},
				keys: map[string]func() tea.Cmd{"y": func() tea.Cmd {
					project := x.place.project
					return x.act("abandoned", x.goBack, func(ctx context.Context) error {
						return x.api.Call(ctx, "/op/plan/abandon", server.NameRequest{Name: project}, &server.Empty{})
					})
				}}}
		}
	default:
		x.input.key(k)
	}
	return nil
}

// talking says whether there is a conversation that is not over.
func (x *Model) talking() bool { return x.talk != nil && !x.talk.State.Final() }

// maxFile is the longest file that can be given as a spec, in bytes (starting value).
const maxFile = 200_000

// compose turns what was typed into a message, or into a whole spec. Words that
// start with @ name files.
func compose(typed string) (say string, spec *server.Spec, err error) {
	typed = strings.TrimSpace(typed)
	var files []string
	for _, w := range strings.Fields(typed) {
		path, ok := strings.CutPrefix(w, "@")
		if !ok || path == "" {
			continue
		}
		path = home(path)
		b, err := os.ReadFile(path)
		switch {
		case errors.Is(err, os.ErrNotExist) && !strings.ContainsAny(path, "./"):
			continue // just a word
		case err != nil:
			return "", nil, err
		case len(b) > maxFile:
			return "", nil, fmt.Errorf("%s is too long for a spec (%d bytes)", path, len(b))
		case !utf8.Valid(b):
			return "", nil, fmt.Errorf("%s is not a text file", path)
		}
		if strings.HasSuffix(path, ".json") && w == typed {
			spec = &server.Spec{}
			d := json.NewDecoder(strings.NewReader(string(b)))
			d.DisallowUnknownFields()
			if err := d.Decode(spec); err != nil {
				return "", nil, fmt.Errorf("%s is not a spec that Balto wrote: %w", path, err)
			}
			return "", spec, nil
		}
		files = append(files, "From "+filepath.Base(path)+":\n\n"+strings.TrimSpace(string(b)))
	}
	return strings.Join(append([]string{typed}, files...), "\n\n"), nil, nil
}

// send says what was typed. The first time, it also starts the conversation.
func (x *Model) send() tea.Cmd {
	say, spec, err := compose(x.input.String())
	if err != nil {
		x.tell(false, "%s", err)
		return nil
	}
	if say == "" && spec == nil {
		return nil
	}
	if !x.talking() && x.target == 0 && !x.fresh {
		if runs := x.running(); len(runs) > 0 {
			x.about(runs)
			return nil
		}
	}
	q := server.OpenRequest{Project: x.place.project, Spec: spec}
	if !x.talking() {
		q.Run, q.New = x.target, x.fresh
	}
	typed, at := x.input, x.place
	if x.talking() {
		x.remember()
	}
	x.input, x.up = editor{}, 0
	x.target, x.fresh = 0, false
	return x.act("", nil, func(ctx context.Context) (err error) {
		defer func() {
			if err != nil && x.ctx.Err() == nil {
				err = &unsent{err, typed, at}
			}
		}()
		if err := x.api.Call(ctx, "/op/plan/open", q, &server.OpenReply{}); err != nil || spec != nil {
			return err
		}
		return x.api.Call(ctx, "/op/plan/say", server.TalkRequest{Project: q.Project, Text: say}, &server.Empty{})
	})
}

func (x *Model) running() []server.RunLine {
	if x.over != nil {
		for _, p := range x.over.Projects {
			if p.Name == x.place.project {
				return p.Runs
			}
		}
	}
	return nil
}

// about asks what a new conversation is about, as there is work in progress.
func (x *Model) about(runs []server.RunLine) {
	d := &dialog{title: "What is this about?", verb: "choose", body: wrapped("This project has work in progress.", 56, muted)}
	for _, r := range runs {
		d.items = append(d.items, "a change to: "+r.Title)
	}
	d.items = append(d.items, "something new")
	d.done = func(d *dialog) tea.Cmd {
		if d.at < len(runs) {
			x.target = runs[d.at].ID
		} else {
			x.fresh = true
		}
		return x.send()
	}
	x.dialog = d
}

func (x *Model) signOff() {
	if !x.talking() || x.talk.Draft == nil {
		x.tell(true, "there is no spec to sign off yet")
		return
	}
	d, project := x.talk.Draft, x.place.project
	if d.Signed {
		x.tell(true, "you have signed this version off already")
		return
	}
	body := wrapped(fmt.Sprintf("Version %d, with %d requirements. The swarm builds exactly this.", d.Version, len(d.Spec.Requirements)), 56, text)
	switch {
	case !d.Read:
		body = append(body, wrapped("An auditor reads it first. If something is unclear, it comes back to you.", 56, muted)...)
	case len(d.Findings) > 0:
		body = append(body, wrapped(fmt.Sprintf("The auditor still finds %s unclear.", count(len(d.Findings), "thing")), 56, warn)...)
	}
	x.dialog = &dialog{title: "Sign off?", body: body, hints: []run{{"y", accent}, {" sign off  ", muted}}, keys: map[string]func() tea.Cmd{"y": func() tea.Cmd {
		x.waiting = true
		return x.act("signed off", nil, func(ctx context.Context) error {
			return x.api.Call(ctx, "/op/plan/signoff", server.TalkRequest{Project: project, Version: d.Version}, &server.Empty{})
		})
	}}}
}

// editSpec opens the spec in the user's own editor.
func (x *Model) editSpec() tea.Cmd {
	if !x.talking() || x.talk.Draft == nil {
		x.tell(true, "there is no spec to edit yet")
		return nil
	}
	before, err := json.MarshalIndent(x.talk.Draft.Spec, "", "  ")
	if err != nil {
		x.tell(false, "%s", err)
		return nil
	}
	f, err := os.CreateTemp("", "balto-spec-*.json")
	if err != nil {
		x.tell(false, "%s", err)
		return nil
	}
	path, project := f.Name(), x.place.project
	_, err = f.Write(append(before, '\n'))
	if err = errors.Join(err, f.Close()); err != nil {
		x.tell(false, "%s", err)
		return nil
	}
	program := os.Getenv("VISUAL")
	if program == "" {
		program = os.Getenv("EDITOR")
	}
	if program == "" {
		program = "vi"
	}
	args := append(strings.Fields(program), path)
	return tea.ExecProcess(exec.Command(args[0], args[1:]...), func(err error) tea.Msg {
		if err != nil {
			return doneMsg{err: fmt.Errorf("%s: %w", program, err)}
		}
		after, err := os.ReadFile(path)
		if err != nil {
			return doneMsg{err: err}
		}
		if strings.TrimSpace(string(after)) == string(before) {
			os.Remove(path)
			return doneMsg{said: "nothing changed"}
		}
		var spec server.Spec
		d := json.NewDecoder(strings.NewReader(string(after)))
		d.DisallowUnknownFields()
		if err := d.Decode(&spec); err != nil {
			return doneMsg{err: fmt.Errorf("your version is kept in %s, but cannot be read: %w", path, err)}
		}
		ctx, cancel := context.WithTimeout(x.ctx, time.Minute)
		defer cancel()
		var v server.VersionReply
		if err := x.api.Call(ctx, "/op/plan/edit", server.TalkRequest{Project: project, Spec: &spec}, &v); err != nil {
			return doneMsg{err: fmt.Errorf("your version is kept in %s: %w", path, err)}
		}
		os.Remove(path)
		return doneMsg{said: fmt.Sprintf("saved as version %d", v.Version)}
	})
}

// unsent is a message that did not arrive. It goes back into the field.
type unsent struct {
	error
	typed editor
	at    place
}

func (u *unsent) Unwrap() error { return u.error }

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
