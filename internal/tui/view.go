package tui

import (
	"fmt"
	rgb "image/color"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	m "balto/internal/machine"
	"balto/internal/server"
)

const (
	leastW = 72
	leastH = 20
	sideW  = 37 // the column on the right
)

func (x *Model) View() tea.View {
	v := tea.NewView(x.draw().String())
	v.AltScreen = true
	v.BackgroundColor = rgb.RGBA{uint8(bgBase >> 16), uint8(bgBase >> 8 & 255), uint8(bgBase & 255), 255}
	v.WindowTitle = "balto"
	if n := len(x.needs()); n > 0 {
		v.WindowTitle = fmt.Sprintf("balto (%d for you)", n)
	}
	return v
}

func (x *Model) draw() *canvas {
	c := newCanvas(x.w, x.h)
	if x.w < leastW || x.h < leastH {
		c.text(0, 0, x.w, fmt.Sprintf("balto needs %d by %d; this window is %d by %d", leastW, leastH, x.w, x.h), text)
		return c
	}
	switch x.place.screen {
	case mainScreen:
		x.drawMain(c)
	case deskScreen:
		x.drawDesk(c)
	case pieceScreen:
		x.drawPiece(c)
	case specScreen:
		x.drawSpec(c)
	case readScreen:
		x.drawRead(c)
	}
	switch {
	case x.lost != "":
		c.runs(2, c.h-2, c.w-4, run{"✗ ", bad}, run{"cannot reach the server; is balto serve running?", text})
	case x.said != "" && x.saidOK:
		c.runs(2, c.h-2, c.w-4, run{"✓ ", good}, run{x.said, text})
	case x.said != "":
		c.runs(2, c.h-2, c.w-4, run{"✗ ", bad}, run{x.said, text})
	}
	if x.dialog != nil {
		x.dialog.draw(c)
	}
	return c
}

func header(c *canvas, left, right []run) {
	c.fill(rect{0, 0, c.w, 1}, bgBar)
	end := c.right(c.w-2, 0, right...)
	c.runs(2, 0, end-4, append([]run{{"balto ", accent}}, left...)...)
}

type hint struct {
	key, verb string
	off       bool
}

// footer shows the keys. When there is too little room, the last ones are left out.
func footer(c *canvas, keys ...hint) {
	y := c.h - 1
	c.fill(rect{0, y, c.w, 1}, bgBar)
	draw := func(h hint) []run {
		if h.off {
			return []run{{h.key + " " + h.verb, faint}}
		}
		return []run{{h.key, accent}, {" " + h.verb, muted}}
	}
	var right []run
	if last := keys[len(keys)-1]; last.verb == "quit" {
		keys = keys[:len(keys)-1]
		if last.key == "q" {
			right = append(draw(hint{key: "?", verb: "help"}), run{"  ", muted})
		}
		right = append(right, draw(last)...)
	}
	end := c.right(c.w-1, y, right...)
	at := 1
	for _, h := range keys {
		rs := draw(h)
		if at+size(rs)+2 > end {
			return
		}
		at = c.runs(at, y, end-at, rs...) + 2
	}
}

// ago is a length of time in a few characters.
func ago(d time.Duration) string {
	switch {
	case d < 0:
		return "0s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd", int(d.Hours())/24)
}

func (x *Model) since(t time.Time) string {
	if x.over == nil {
		return ""
	}
	return ago(x.over.Now.Sub(t))
}

func clock(t time.Time) string { return t.Local().Format("15:04") }

// roomy says whether the desks fit as boxes.
func (x *Model) roomy() bool { return x.w >= 112 && x.h >= 28 }

func (x *Model) deskColumns() int {
	if x.roomy() {
		return 4
	}
	return 1
}

func (x *Model) counts() (busy, waiting int) {
	for _, d := range x.over.Desks {
		busy += len(d.Working)
		waiting += d.Waiting
	}
	return busy + len(x.over.Testing), waiting
}

// resting says why workers take no new work, if any does not.
func (x *Model) resting() (why string, until *time.Time) {
	live := 0
	for _, w := range x.over.Workers {
		if !w.Live {
			continue
		}
		live++
		if w.Paused == "" {
			continue
		}
		if why = w.Paused; w.Until != nil && (until == nil || w.Until.Before(*until)) {
			until = w.Until
		}
	}
	if live == 0 {
		return "no worker is connected", nil
	}
	return
}

// ready says whether something is about to be done.
func (x *Model) ready() bool {
	return len(x.over.Testing) > 0 || slices.ContainsFunc(x.over.Queue, func(q server.Queued) bool { return q.Why == "" })
}

// mood sums up the whole swarm in a few words.
func (x *Model) mood() run {
	busy, waiting := x.counts()
	needs := len(x.needs())
	why, until := x.resting()
	switch {
	case needs == 1:
		return run{"1 thing needs you", warn}
	case needs > 1:
		return run{fmt.Sprintf("%d things need you", needs), warn}
	case busy+waiting == 0:
		return run{"nothing to do; press n to give it a spec", muted}
	case busy == 0 && until != nil && !x.ready():
		return run{"resting until " + clock(*until), muted}
	case busy == 0 && why != "" && !x.ready():
		return run{why, warn}
	case x.over.UserActed != nil:
		return run{"on its own for " + x.since(*x.over.UserActed), muted}
	}
	return run{"at work", muted}
}

func (x *Model) drawMain(c *canvas) {
	if x.over == nil {
		header(c, nil, nil)
		if x.lost == "" {
			c.text(2, 2, c.w, "Looking...", muted)
		}
		footer(c, hint{key: "q", verb: "quit"})
		return
	}
	o := x.over
	busy, waiting := x.counts()
	needs := x.needs()
	diamond := faint
	if len(needs) > 0 {
		diamond = warn
	}
	left := []run{x.mood()}
	if c.w >= 100 {
		left = []run{{"all projects   ", text}, x.mood()}
	}
	header(c, left, []run{{"● ", blue}, {fmt.Sprint(busy), strong}, {" working   ", muted},
		{"○ ", muted}, {fmt.Sprint(waiting), strong}, {" waiting   ", muted}, {"◇ ", diamond}, {fmt.Sprint(len(needs)), strong}, {" for you", muted}})
	top := 2
	if x.roomy() {
		w := (c.w - 2 - 6) / 4
		for i, d := range o.Desks {
			x.drawDeskBox(c, rect{1 + i%4*(w+2), top + i/4*5, w, 5}, d, x.focus == onDesks && i == x.desk)
		}
		top += (len(o.Desks)+3)/4*5 + 1
	} else {
		for i, d := range o.Desks {
			x.drawDeskLine(c, top+i, d, x.focus == onDesks && i == x.desk)
		}
		top += len(o.Desks) + 1
	}
	bottom := c.h - 2
	if c.w >= 100 {
		x.drawQueue(c, rect{2, top, c.w - sideW - 7, bottom - top})
		x.drawSide(c, rect{c.w - sideW - 2, top, sideW, bottom - top}, needs)
	} else {
		x.drawQueue(c, rect{2, top, c.w - 4, bottom - top - 2})
		if len(needs) > 0 {
			st := text
			if x.focus == onNeeds {
				st = strong
			}
			c.runs(2, bottom-1, c.w-4, run{"◇ ", warn}, run{needs[min(x.need, len(needs)-1)].Project + "  ", strong}, run{needText(needs[min(x.need, len(needs)-1)]), st})
		} else if len(o.Workers) > 0 {
			c.row(2, bottom-1, c.w-4, row{left: []run{{o.Workers[0].Name + "  ", text}, {limits(o.Workers[0]), muted}}})
		}
	}
	footer(c, hint{key: map[bool]string{true: "↑↓←→", false: "↑↓"}[x.roomy()], verb: "move"}, hint{key: "enter", verb: "open"}, hint{key: "tab", verb: "desks, queue, for you"},
		hint{key: "n", verb: "new spec"}, hint{key: "a", verb: "answer", off: len(needs) == 0}, hint{key: "p", verb: "projects"}, hint{key: "q", verb: "quit"})
}

// many is the number of waiting jobs from which a desk stands out (starting value).
const many = 4

func dots(d server.DeskLine, room int) []run {
	on, off := len(d.Working), d.Waiting
	if on+off > room {
		on = min(on, room-1)
		off = room - on
	}
	return []run{{strings.Repeat("●", on), blue}, {strings.Repeat("○", off), muted}}
}

// idle says why nobody works on what is waiting at a desk, or on one job there.
func (x *Model) idle(why string) string {
	switch why {
	case "paused":
		return "its run is paused"
	case "at its limit":
		return "its run is at its limit"
	case "over budget":
		return "its budget is used up"
	case "tries again soon":
		return "it tries again soon"
	case "no worker can do it":
		return "no worker can do it"
	case "resting":
		if _, until := x.resting(); until != nil {
			return "resting until " + clock(*until)
		}
		return "its worker is paused"
	}
	if busy, slots := x.slots(); slots > busy {
		return "about to start"
	}
	return "no agent is free"
}

func (x *Model) slots() (busy, all int) {
	for _, w := range x.over.Workers {
		if w.Live {
			busy += w.Busy
			all += w.Busy + w.Free
		}
	}
	return
}

// held says what holds up the first job at a desk.
func (x *Model) held(desk string) string {
	for _, q := range x.over.Queue {
		if q.Desk == desk {
			return q.Why
		}
	}
	return ""
}

func waits(n int) run {
	st := text
	if n >= many {
		st = warn
	}
	return run{fmt.Sprintf("%d waiting", n), st}
}

func (x *Model) drawDeskBox(c *canvas, r rect, d server.DeskLine, on bool) {
	border, title := line, muted
	if on {
		border = style{fg: fgFocus}
	}
	if len(d.Working)+d.Waiting > 0 {
		title = strong
	}
	c.box(r, d.Name, border, title)
	in := r.w - 4
	if len(d.Working)+d.Waiting == 0 {
		c.text(r.x+2, r.y+1, in, "nothing waiting", faint)
	} else {
		c.runs(r.x+2, r.y+1, in, dots(d, in-12)...)
		if d.Waiting > 0 {
			c.right(r.x+r.w-2, r.y+1, waits(d.Waiting))
		}
	}
	for i, w := range d.Working[:min(len(d.Working), 2)] {
		c.runs(r.x+2, r.y+2+i, in, run{fmt.Sprintf("%-3d", w.Piece), muted}, run{doing(w.Doing), text})
	}
	if len(d.Working) == 0 && d.Waiting > 0 {
		c.text(r.x+2, r.y+2, in, x.idle(x.held(d.Name)), faint)
	}
	if len(d.Working) < 2 && d.Done > 0 {
		c.right(r.x+r.w-2, r.y+3, run{fmt.Sprintf("%d done today", d.Done), faint})
	}
}

func (x *Model) drawDeskLine(c *canvas, y int, d server.DeskLine, on bool) {
	name, rest := muted, faint
	if len(d.Working)+d.Waiting > 0 {
		name, rest = strong, text
	}
	if on {
		c.fill(rect{1, y, c.w - 2, 1}, bgSelect)
	}
	c.text(2, y, 14, d.Name, name)
	c.runs(17, y, 10, dots(d, 10)...)
	if d.Waiting > 0 {
		c.right(39, y, waits(d.Waiting))
	}
	what := ""
	if len(d.Working) > 0 {
		what = fmt.Sprintf("%d %s", d.Working[0].Piece, doing(d.Working[0].Doing))
		if n := len(d.Working); n > 1 {
			what = fmt.Sprintf("%s, and %d more", what, n-1)
		}
	}
	end := c.w - 2
	if d.Done > 0 {
		end = c.right(end, y, run{fmt.Sprintf("%d done", d.Done), faint}) - 1
	}
	c.text(41, y, end-41, what, rest)
}

func doing(s string) string {
	if s == "" {
		return "starting"
	}
	return s
}

func (x *Model) drawQueue(c *canvas, r rect) {
	// Balto runs the tests itself, which can take long and needs no agent.
	if t := x.over.Testing; len(t) > 0 {
		c.heading(r.x, r.y, r.w, "Running tests", "this needs no agent")
		shown := t[:min(len(t), max(1, r.h/3))]
		for i, w := range shown {
			doing := map[string]string{"testing": "the new tests, and all others", "breaking": "with bugs planted", "audit": "the auditor's tests", "landing": "once more, before landing"}[w.Purpose]
			c.row(r.x+1, r.y+1+i, r.w-2, row{left: []run{{"● ", blue}, {fmt.Sprintf("%d ", w.Piece), muted}, {w.Title, text}, {"  " + doing, faint}}, right: []run{{x.since(w.Since), muted}}})
		}
		r.y, r.h = r.y+len(shown)+2, r.h-len(shown)-2
	}
	q := x.over.Queue
	room := r.h - 1
	note := ""
	if len(q) > room {
		note = fmt.Sprintf("%d of %d", room, len(q))
	}
	c.heading(r.x, r.y, r.w, "Next in the queue", note)
	if len(q) == 0 {
		c.text(r.x+1, r.y+1, r.w, "empty", faint)
		return
	}
	x.queued = min(x.queued, len(q)-1)
	from := max(0, x.queued-room+1)
	end := r.x + r.w
	for i := from; i < min(len(q), from+room); i++ {
		j, y := q[i], r.y+1+i-from
		if x.focus == onQueue && i == x.queued {
			c.fill(rect{r.x, y, r.w, 1}, bgSelect)
		}
		c.text(r.x+1, y, 13, j.Desk, strong)
		c.right(r.x+18, y, run{fmt.Sprint(j.Piece), muted})
		c.right(end-1, y, run{x.since(j.Since), muted})
		side := 0
		if r.w >= 64 {
			side = 24
			c.text(end-side, y, 8, j.Project, muted)
			why := map[string]string{"paused": "paused", "at its limit": "at limit", "over budget": "budget", "tries again soon": "retries", "resting": "resting", "no worker can do it": "nobody"}[j.Why]
			if strings.HasPrefix(j.Why, "after ") {
				why = j.Why
			}
			c.text(end-side+9, y, 8, why, faint)
		} else {
			side = 8
		}
		c.text(r.x+20, y, end-side-1-r.x-20, j.Title, text)
	}
}

func needText(n server.Need) string {
	switch n.Kind {
	case "reply":
		return "the planner has a question"
	case "signoff":
		return "a spec to sign off"
	case "stuck":
		return fmt.Sprintf("piece %d is stuck", n.Piece)
	case "trust":
		return "its check found concerns"
	case "landing":
		return "finished work cannot land"
	case "budget":
		return "its budget is used up"
	case "limit":
		return fmt.Sprintf("run %d used all its agents", n.Run)
	}
	return n.What
}

func limits(w server.WorkerNow) string {
	switch {
	case !w.Live:
		return "not connected"
	case w.Paused != "" && w.Until != nil:
		return "rests until " + clock(*w.Until)
	case w.Paused != "":
		return w.Paused
	}
	if u, ok := w.Used["five_hour"]; ok {
		return fmt.Sprintf("%.0f%% of five hours used", u*100)
	}
	return count(w.Busy, "agent") + " at work"
}

func (x *Model) drawSide(c *canvas, r rect, needs []server.Need) {
	o := x.over
	room := max(2, r.h-8)
	if len(needs) == 0 {
		c.heading(r.x, r.y, r.w, "For you", "")
		c.text(r.x, r.y+1, r.w, "nothing", muted)
	} else {
		c.heading(r.x, r.y, r.w, "For you", fmt.Sprint(len(needs)))
		x.need = min(x.need, len(needs)-1)
		from := max(0, x.need-room+1)
		for i := from; i < min(len(needs), from+room); i++ {
			y := r.y + 1 + i - from
			if x.focus == onNeeds && i == x.need {
				c.fill(rect{r.x, y, r.w, 1}, bgSelect)
			}
			c.runs(r.x, y, r.w, run{"◇ ", warn}, run{needs[i].Project, strong}, run{"  " + needText(needs[i]), text})
		}
	}
	y := r.y + r.h - 6
	busy, slots := x.slots()
	live := slices.ContainsFunc(o.Workers, func(w server.WorkerNow) bool { return w.Live })
	note := "resting"
	switch why, until := x.resting(); {
	case !live:
		note = why
	case slices.ContainsFunc(o.Workers, func(w server.WorkerNow) bool { return w.Live && w.Paused == "" }):
		note = fmt.Sprintf("%d of %d busy", busy, slots)
	case until == nil:
		note = "stopped"
	}
	c.heading(r.x, y, r.w, "Agents", note)
	if i := slices.IndexFunc(o.Workers, func(w server.WorkerNow) bool { return w.Live }); i >= 0 {
		w := o.Workers[i]
		if u, ok := w.Used["five_hour"]; ok {
			c.text(r.x, y+1, 10, w.Name, text)
			gauge(c, r.x+11, y+1, r.w-11, u)
		} else {
			c.text(r.x, y+1, r.w, w.Name, text)
		}
		c.text(r.x, y+2, r.w, side(w), muted)
	} else {
		c.text(r.x, y+1, r.w, "start one with: balto worker", muted)
	}
	stuck := muted
	if o.Stuck > 0 {
		stuck = warn
	}
	c.runs(r.x, y+5, r.w, run{"today  ", faint}, run{fmt.Sprint(o.Landed), strong}, run{" landed  ", muted}, run{fmt.Sprint(o.SentBack), strong}, run{" sent back", muted},
		run{fmt.Sprintf("  %d stuck", o.Stuck), stuck})
}

// side is the line under a worker's gauge.
func side(w server.WorkerNow) string {
	if w.Paused != "" && w.Until != nil {
		return "of five hours, goes on at " + clock(*w.Until)
	}
	if _, ok := w.Used["five_hour"]; ok && w.Paused == "" {
		s := "of five hours"
		if u, ok := w.Used["seven_day"]; ok {
			s += fmt.Sprintf(", %.0f%% of the week", u*100)
		}
		return s
	}
	return limits(w)
}

func gauge(c *canvas, x, y, w int, part float64) {
	st := good
	if part >= 0.8 {
		st = bad
	} else if part >= 0.5 {
		st = warn
	}
	n := w - 6
	full := max(0, min(n, int(part*float64(n)+0.5)))
	c.text(x, y, full, strings.Repeat("━", full), st)
	c.text(x+full, y, n-full, strings.Repeat("─", n-full), line)
	c.right(x+w, y, run{fmt.Sprintf("%.0f%%", part*100), text})
}

// deskRow is a job on the desk screen.
type deskRow struct {
	attempt int64 // 0 while it waits
	piece   int64
	project string
	duty    m.Duty
	row     row
}

func (x *Model) deskJobs() (js []deskRow) {
	d := x.deskNow
	if d == nil {
		return nil
	}
	label := func(piece int64, title string) []run { return []run{{fmt.Sprintf("%d ", piece), muted}, {title, text}} }
	for _, w := range d.Working {
		js = append(js, deskRow{w.Attempt, w.Piece, w.Project, w.Duty, row{left: append([]run{{" ● ", blue}}, label(w.Piece, w.Title)...), right: []run{{x.since(w.Since) + " ", muted}}}})
	}
	for _, q := range d.Waiting {
		js = append(js, deskRow{0, q.Piece, q.Project, q.Duty, row{left: append([]run{{" ○ ", muted}}, label(q.Piece, q.Title)...), right: []run{{x.since(q.Since) + " ", muted}}}})
	}
	for _, f := range d.Done {
		mark := run{" ✓ ", good}
		if f.Outcome != "done" {
			mark = run{" ✗ ", bad}
		}
		js = append(js, deskRow{f.Attempt, f.Piece, "", "", row{left: []run{mark, {fmt.Sprintf("%d %s", f.Piece, f.Title), muted}}, right: []run{{x.since(f.Ended) + " ", faint}}}})
	}
	return
}

func (x *Model) deskJob() *deskRow {
	js := x.deskJobs()
	if x.picked >= len(js) {
		return nil
	}
	return &js[x.picked]
}

func (x *Model) drawDesk(c *canvas) {
	d := x.deskNow
	keys := []hint{{key: "↑↓", verb: "job"}, {key: "enter", verb: "open piece"}, {key: "esc", verb: "back"}, {key: "pgup pgdn", verb: "scroll"}, {key: "f", verb: "follow"}, {key: "q", verb: "quit"}}
	footer(c, keys...)
	if d == nil {
		header(c, []run{{"desks", muted}, {" › ", faint}, {x.place.desk, strong}}, nil)
		return
	}
	header(c, []run{{"desks", muted}, {" › ", faint}, {d.Name, strong}}, []run{{"● ", blue}, {fmt.Sprint(len(d.Working)), strong}, {" working   ", muted}, {"○ ", muted}, {fmt.Sprint(len(d.Waiting)), strong}, {" waiting", muted}})
	w := max(30, min(44, c.w*37/100))
	bottom := c.h - 2
	// The list, with the headings between the jobs.
	var rows []row
	at := 0
	jobs := x.deskJobs()
	head := func(title string, n int) {
		if len(rows) > 0 {
			rows = append(rows, row{})
		}
		k := len([]rune(title)) + len(fmt.Sprint(n)) + 2
		rows = append(rows, row{left: []run{{title, strong}, {fmt.Sprintf(" %d ", n), muted}, {strings.Repeat("─", max(0, w-k)), line}}})
	}
	next := func(n int) {
		for range n {
			j := jobs[0]
			jobs = jobs[1:]
			if len(x.deskJobs())-len(jobs)-1 == x.picked {
				j.row.bg, at = bgSelect, len(rows)
			}
			rows = append(rows, j.row)
		}
	}
	head("Working", len(d.Working))
	next(len(d.Working))
	head("Waiting", len(d.Waiting))
	next(len(d.Waiting))
	head("Done", len(d.Done))
	next(len(d.Done))
	list := rect{2, 2, w, bottom - 2 - 5}
	c.rows(list, rows, max(0, min(at-list.h/2, len(rows)-list.h)))
	y := bottom - 4
	c.heading(2, y, w, "This desk", "")
	c.runs(2, y+1, w, run{fmt.Sprintf("%d of %d", d.OneGo, d.Pieces), strong}, run{" done in one go", muted})
	if d.Usual > 0 {
		c.runs(2, y+2, w, run{length(d.Usual), strong}, run{" for a usual job", muted})
	}
	c.text(2, y+3, w, strings.Join(d.Models, ", "), muted)

	c.vline(w+3, 2, bottom-2)
	x.drawLog(c, rect{w + 5, 2, c.w - w - 7, bottom - 2})
}

func length(seconds float64) string {
	if seconds < 60 {
		return fmt.Sprintf("%.0fs", seconds)
	}
	return fmt.Sprintf("%dm %ds", int(seconds)/60, int(seconds)%60)
}

var past = map[string]string{"reading": "read", "editing": "edited", "running": "ran", "searching": "searched", "looking": "looked", "fetching": "fetched",
	"starting": "started", "trying": "tried", "checking": "checked", "submit": "handed in", "get": "read"}

// did turns what an agent was doing into what it did.
func did(s string) string {
	first, rest, _ := strings.Cut(s, " ")
	if p := past[first]; p != "" {
		return strings.TrimSpace(p + " " + rest)
	}
	return s
}

func (x *Model) drawLog(c *canvas, r rect) {
	j := x.deskJob()
	if j == nil {
		c.text(r.x, r.y, r.w, "Nothing has been done at this desk yet.", faint)
		return
	}
	if j.attempt == 0 {
		c.heading(r.x, r.y, r.w, "Waiting", fmt.Sprintf("piece %d", j.piece))
		why := ""
		for _, q := range x.deskNow.Waiting {
			if q.Piece == j.piece {
				why = q.Why
			}
		}
		if x.over != nil {
			c.text(r.x, r.y+2, r.w, x.idle(why), muted)
		}
		return
	}
	l := x.log
	if l == nil || l.Attempt != j.attempt {
		return
	}
	title, note := "Live", fmt.Sprintf("piece %d", l.Piece)
	if l.Ended != nil {
		title = "What it did"
	}
	if l.Try > 1 {
		note += fmt.Sprintf(", try %d", l.Try)
	}
	c.heading(r.x, r.y, r.w, title, note+", "+l.Model)
	if l.Why != "" {
		ls := wrap(l.Why, r.w)
		ls = ls[:min(len(ls), 3)]
		y := r.y + r.h - len(ls) - 1
		c.heading(r.x, y, r.w, "Why another try", "")
		for i, s := range ls {
			c.text(r.x, y+1+i, r.w, s, muted)
		}
		r.h = y - r.y - 1
	}
	rows := steps(l, r.w)
	if l.Reason != "" {
		rows = append(append(rows, row{}), wrapped(l.Reason, r.w, warn)...)
	}
	if len(rows) == 0 {
		rows = []row{plain("No steps were kept for this one.", faint)}
	}
	room := r.h - 2
	x.up = max(0, min(x.up, len(rows)-room))
	c.rows(rect{r.x, r.y + 2, r.w, room}, rows, max(0, len(rows)-room-x.up))
}

func steps(l *server.AgentLog, w int) (rows []row) {
	gap := func() {
		if len(rows) > 0 && len(rows[len(rows)-1].left) > 0 {
			rows = append(rows, row{})
		}
	}
	lastSaid := false
	for i := 0; i < len(l.Steps); i++ {
		s := l.Steps[i]
		if s.Kind == "said" {
			gap()
			rows = append(rows, wrapped(s.Text, w, text)...)
			lastSaid = true
			continue
		}
		if lastSaid {
			gap()
			lastSaid = false
		}
		times := 1
		for i+1 < len(l.Steps) && l.Steps[i+1].Kind == s.Kind && l.Steps[i+1].Text == s.Text && l.Steps[i+1].Failed == s.Failed {
			i++
			times++
		}
		mark, what, st := run{"✓ ", good}, did(s.Text), muted
		if s.Failed {
			mark = run{"✗ ", bad}
		} else if i == len(l.Steps)-1 && l.Ended == nil {
			mark, what, st = run{"● ", blue}, s.Text, strong
		}
		if times > 1 {
			what += fmt.Sprintf(" ×%d", times)
		}
		rows = append(rows, row{left: []run{mark, {what, st}}})
	}
	return
}

var stages = []string{"spec", "plan", "build", "tests", "break", "audit", "write up", "land"}

// stage is how many stages are behind a piece.
func stage(s m.State) int {
	switch s {
	case m.Designing, m.Waiting:
		return 1
	case m.Building:
		return 2
	case m.Testing, m.Arbitration:
		return 3
	case m.Breaking:
		return 4
	case m.Auditing:
		return 5
	case m.Describing:
		return 6
	case m.Landing:
		return 7
	case m.Accepted:
		return 8
	}
	return 0
}

func track(c *canvas, x, y int, p *server.PieceDetail) {
	at, stuck := stage(p.State), p.State == m.Stuck
	if stuck {
		for _, t := range p.History {
			if t.To == string(m.Stuck) {
				at = stage(m.State(t.From))
			}
		}
	}
	w := max(1, min(4, (c.w-4-70)/7))
	for i, name := range stages {
		mark, st, rule := run{"· ", faint}, faint, line
		dash := "─"
		switch {
		case i < at:
			mark, st, rule, dash = run{"✓ ", good}, muted, good, "━"
		case i == at && stuck:
			mark, st = run{"✗ ", bad}, strong
		case i == at:
			mark, st = run{"● ", blue}, strong
		}
		x = c.runs(x, y, c.w-x, mark, run{name, st})
		if i < len(stages)-1 {
			x = c.runs(x, y, c.w-x, run{" " + strings.Repeat(dash, w) + " ", rule})
		}
	}
}

func proven(r server.Proof) bool { return r.Built && r.Audited && (r.Judged || r.Broken) }

func (x *Model) drawPiece(c *canvas) {
	p := x.piece
	footer(c, hint{key: "↑↓", verb: "requirement"}, hint{key: "enter", verb: "its tests"}, hint{key: "esc", verb: "back"}, hint{key: "d", verb: "code changes"}, hint{key: "g", verb: "give advice", off: p == nil || p.State != m.Stuck},
		hint{key: "q", verb: "quit"})
	if p == nil {
		header(c, []run{{fmt.Sprintf("piece %d", x.place.piece), muted}}, nil)
		return
	}
	state := run{strings.ReplaceAll(string(p.State), "_", " "), muted}
	switch p.State {
	case m.Accepted:
		state = run{"landed", good}
		if p.Commit != "" {
			state.s += " as " + p.Commit[:min(len(p.Commit), 10)]
		}
	case m.Stuck:
		state = run{"stuck", warn}
	case m.Flagged:
		state = run{"concerns found", warn}
	}
	title := []run{{p.Project, text}, {" › ", faint}}
	if p.Parent != nil {
		title = append(title, run{fmt.Sprintf("piece %d", *p.Parent), muted}, run{" › ", faint})
	}
	header(c, append(title, run{p.Spec.Title, strong}), []run{{fmt.Sprintf("piece %d   ", p.ID), muted}, state})
	track(c, 2, 2, p)

	sided := c.w >= 112
	w := c.w - 4
	if sided {
		w = c.w - sideW - 7
	}
	done := 0
	for _, r := range p.Proof {
		if proven(r) {
			done++
		}
	}
	c.heading(2, 4, w, "What you asked for", fmt.Sprintf("%s, %d proven", count(len(p.Proof), "requirement"), done))
	marks := 2 + w - 31
	for i, h := range []string{"tests", "built", "breaks", "audit"} {
		c.text(marks+i*8, 5, 8, h, style{fg: fgMuted, bold: true})
	}
	room := min(len(p.Proof), max(3, c.h-19))
	if !sided {
		room = min(room, max(3, c.h-19))
	}
	x.req = max(0, min(x.req, len(p.Proof)+len(p.Pieces)-1))
	at := min(x.req, len(p.Proof)-1)
	from := max(0, min(at-room/2, len(p.Proof)-room))
	for i := from; i < from+room; i++ {
		r, y := p.Proof[i], 6+i-from
		st := text
		if i == x.req {
			c.fill(rect{2, y, w, 1}, bgSelect)
			st = strong
		}
		c.right(5, y, run{fmt.Sprint(r.Number), faint})
		c.text(6, y, marks-7, r.Text, st)
		tests, failed := fmt.Sprintf("✓ %d", len(r.Tests)), false
		for _, t := range r.Tests {
			failed = failed || t.Passed != nil && !*t.Passed
		}
		mark := run{tests, good}
		switch {
		case r.Judged:
			mark = run{"judged", muted}
		case failed:
			mark = run{"✗", bad}
		case len(r.Tests) == 0:
			mark = run{"·", faint}
		}
		c.runs(marks, y, 8, mark)
		for k, ok := range []bool{r.Built, r.Broken, r.Audited} {
			mark := run{"·", faint}
			if ok {
				mark = run{"✓", good}
			} else if k == 1 && r.Judged {
				mark = run{"-", faint}
			} else if k == 2 && p.State == m.Auditing {
				mark = run{"●", blue}
			}
			c.runs(marks+8+k*8, y, 7, mark)
		}
	}
	y := 6 + room + 1
	bottom := c.h - 2
	if len(p.Proof) > 0 {
		r := p.Proof[at]
		if sided {
			x.drawRequirement(c, rect{c.w - sideW - 2, 4, sideW, y - 5}, r)
		} else {
			ls := wrap(r.Text, w)
			n := min(len(ls), 3)
			c.heading(2, y, w, fmt.Sprintf("Requirement %d", r.Number), "")
			for i, l := range ls[:n] {
				c.text(2, y+1+i, w, l, text)
			}
			y += n + 2
		}
	}
	full := c.w - 4
	if len(p.Pieces) > 0 && y+2 < bottom {
		c.heading(2, y, full, "Its pieces", p.SplitReason)
		state := map[int64]m.State{}
		for _, q := range p.Pieces {
			state[q.Piece] = q.State
		}
		shown := min(len(p.Pieces), max(1, bottom-y-4))
		from := max(0, min(x.req-len(p.Proof)-shown+1, len(p.Pieces)-shown)) // keeps the selected one in view
		for i, q := range p.Pieces[from : from+shown] {
			at := y + 1 + i
			st := text
			if len(p.Proof)+from+i == x.req {
				c.fill(rect{2, at, full, 1}, bgSelect)
				st = strong
			}
			var waits []string
			for _, a := range q.After {
				if state[a] != m.Accepted {
					waits = append(waits, fmt.Sprint(a))
				}
			}
			right := []run{{strings.ReplaceAll(string(q.State), "_", " "), muted}}
			if len(waits) > 0 {
				right = append([]run{{"after " + strings.Join(waits, ", ") + "  ", faint}}, right...)
			}
			c.row(3, at, full-2, row{left: []run{{fmt.Sprintf("%-6d", q.Piece), faint}, {q.Title, st}}, right: right})
		}
		y += shown + 2
	}
	if n := len(p.Working); y+2 < bottom {
		c.heading(2, y, full, "Working now", "")
		if n == 0 {
			c.text(3, y+1, full, map[bool]string{true: "nobody; it is finished", false: "nobody at the moment"}[p.State.Final()], faint)
			n = 1
		}
		shown := min(n, max(1, bottom-y-6))
		for i := range min(shown, len(p.Working)) {
			a := p.Working[i]
			c.row(3, y+1+i, full-2, row{left: []run{{"● ", blue}, {fmt.Sprintf("%-14s", deskName(a.Duty)), strong}, {doing(a.Doing), text}}, right: []run{{a.Model + "  ", faint}, {fmt.Sprintf("%6s", x.since(a.Since)), muted}}})
		}
		y += shown + 2
	}
	if y+1 < bottom {
		c.heading(2, y, full, "Just happened", "")
		for i := 0; i < bottom-y-1 && i < len(p.History); i++ {
			t := p.History[len(p.History)-1-i]
			mark, st := run{"✓ ", good}, muted
			if t.Charged != "" || t.To == string(m.Stuck) {
				mark = run{"✗ ", bad}
			}
			if i == 0 {
				st = text
			}
			what := happened(t)
			if t.Charged != "" && t.Reason != "" {
				what += ": " + t.Reason
			}
			c.runs(3, y+1+i, full-2, run{t.At.Local().Format("15:04:05") + "  ", faint}, mark, run{what, st})
		}
	}
}

func deskName(d m.Duty) string {
	for _, k := range server.Desks {
		if slices.Contains(k.Duties, d) {
			return k.Name
		}
	}
	return string(d)
}

func (x *Model) drawRequirement(c *canvas, r rect, p server.Proof) {
	c.heading(r.x, r.y, r.w, fmt.Sprintf("Requirement %d", p.Number), "")
	ls := wrap(p.Text, r.w)
	keep := min(len(p.Tests), 4)
	if n := r.h - 4 - keep; len(ls) > n && n > 0 {
		ls = append(ls[:n-1:n-1], "⋯")
	}
	y := r.y + 2
	for _, l := range ls {
		c.text(r.x, y, r.w, l, text)
		y++
	}
	if len(p.Tests) == 0 {
		return
	}
	y++
	c.text(r.x, y, r.w, "Proven by", muted)
	for _, t := range p.Tests {
		if y++; y >= r.y+r.h {
			return
		}
		mark := run{"· ", faint}
		if t.Passed != nil && *t.Passed {
			mark = run{"✓ ", good}
		} else if t.Passed != nil {
			mark = run{"✗ ", bad}
		}
		c.runs(r.x, y, r.w, mark, run{t.Name, text})
	}
}

// happened says in plain words what a transition was.
func happened(t server.Transition) string {
	if s := events[m.Kind(t.Event)]; s != "" {
		return s
	}
	return strings.ReplaceAll(t.Event, "_", " ")
}

var events = map[m.Kind]string{
	m.Created: "the work began", m.PlanSubmitted: "a plan was handed in", m.PlanApproved: "the plan was approved", m.PlanRejected: "the plan was sent back",
	m.TestsSubmitted: "the tests were written", m.TestsFair: "the tests match the spec", m.TestsUnfair: "the tests ask for more than the spec, and go back",
	m.WrongSubmitted: "bugs were planted to try the tests", m.ResultSubmitted: "the code was handed in", m.TestsBad: "the tests miss planted bugs, and go back",
	m.SolutionFailed: "the code fails its tests", m.TestQuestioned: "the same test fails again, so a judge looks at it", m.RuledImpl: "the judge ruled against the code",
	m.RuledTest: "the judge ruled against the test", m.TestingPassed: "all tests pass", m.BreaksCaught: "the tests caught every planted bug",
	m.BreaksBad: "the planted bugs do not break anything", m.Conflict: "the project has changed, and the code no longer fits", m.AuditSubmitted: "the auditor handed in its findings",
	m.AuditPassed: "the audit passed", m.AuditFailed: "the audit found a fault", m.JudgePassed: "a judge approved a requirement", m.JudgeFailed: "a judge turned a requirement down",
	m.DescSubmitted: "the description was written", m.DescApproved: "the description is right", m.DescRejected: "the description was sent back",
	m.LandingPassed: "it landed", m.LandingFailed: "the last check before landing failed", m.JobFailed: "an agent ended without an answer", m.JobLost: "a worker was lost; the job goes to another",
	m.RunCancelled: "it was cancelled", m.Retried: "you let it try again", m.SpecChanged: "the spec changed",
	m.PiecesAccepted: "all of its pieces landed, so it is planned again", m.Unblocked: "what it waits for has landed", m.NotWanted: "its parent no longer needs it",
	m.RecipeSubmitted: "a way to build and test the project was handed in", m.RecipeProved: "the server built the project and ran every test that way",
	m.RecipeRefused: "the server tried that way, and it does not work", m.ProjectBroken: "the project fails its own tests, and needs you",
	m.Vetted: "its code was checked, and nothing unsafe was found", m.ConcernsRaised: "the check of its code found concerns, and needs you",
	m.Trusted: "you trusted its code", m.Untrusted: "new commits came from outside, and are checked first",
}

func (x *Model) drawRead(c *canvas) {
	header(c, []run{{x.reading, strong}}, []run{{fmt.Sprintf("line %d of %d", min(x.up+1, len(x.readingRows)), len(x.readingRows)), muted}})
	c.rows(rect{2, 2, c.w - 4, c.h - 4}, x.readingRows, x.up)
	footer(c, hint{key: "↑↓", verb: "scroll"}, hint{key: "space", verb: "next page"}, hint{key: "esc", verb: "back"}, hint{key: "q", verb: "quit"})
}

func (x *Model) drawSpec(c *canvas) {
	t := x.talk
	var state []run
	if t != nil && t.Draft != nil {
		signed := run{"not signed off", warn}
		if t.Draft.Signed {
			signed = run{"signed off", good}
		}
		state = []run{{fmt.Sprintf("version %d, ", t.Draft.Version), muted}, signed}
	}
	name := "new spec"
	if t != nil && t.Target != nil {
		name = fmt.Sprintf("a change to run %d", *t.Target)
	}
	header(c, []run{{x.place.project, text}, {" › ", faint}, {name, strong}}, state)
	w := (c.w - 7) * 55 / 100
	bottom := c.h - 2
	ls, _, _ := x.input.lines(w - 2)
	tall := max(2, min(len(ls), c.h/3))
	y := bottom - tall - 2

	var rows []row
	if t != nil {
		for _, msg := range t.Messages {
			who, st := msg.Author, style{fg: fgPlanner, bold: true}
			switch who {
			case "user":
				who, st = "you", accent
			case "auditor", "analyst":
				st = style{fg: fgWarn, bold: true}
			}
			bar := run{"▌ ", style{fg: st.fg}}
			rows = append(rows, row{left: []run{bar, {who, st}}, right: []run{{clock(msg.At), faint}}})
			body := wrap(msg.Body, w-2)
			if msg.Author == "user" && len(body) > 14 {
				more := len(body) - 12
				body = append(body[:12:12], fmt.Sprintf("... and %d more lines", more))
			}
			for _, l := range body {
				rows = append(rows, row{left: []run{bar, {l, text}}})
			}
			rows = append(rows, row{})
		}
		rows = append(rows, x.turn(w)...)
	} else if x.none {
		rows = wrapped("What should Balto build in "+x.place.project+"?", w, strong)
		rows = append(append(rows, row{}), wrapped("Type it, paste a spec, or give a file: @notes/spec.md\n\nA planner asks what is still open until the spec is solid. Nothing is built before you sign it off.", w, muted)...)
	}
	room := y - 3
	x.up = max(0, min(x.up, len(rows)-room))
	c.rows(rect{2, 2, w, room}, rows, max(0, len(rows)-room-x.up))
	if x.up > 0 {
		c.right(2+w, y-1, run{"more below", faint})
	}

	border := style{fg: fgFocus}
	c.hline(2, y, w, border)
	c.text(2, y+1, 2, "❯", accent)
	prompt := "answer, or say what to change"
	if !x.talking() {
		prompt = "say what you want, paste it, or @file"
	}
	x.input.draw(c, rect{4, y + 1, w - 2, tall}, x.dialog == nil, prompt)
	c.hline(2, y+1+tall, w, border)

	c.vline(w+3, 2, bottom-2)
	x.drawDraft(c, rect{w + 5, 2, c.w - w - 7, bottom - 2})
	canSign := x.talking() && t.Draft != nil && !t.Draft.Signed
	footer(c, hint{key: "enter", verb: "send"}, hint{key: "ctrl+s", verb: "sign off", off: !canSign}, hint{key: "esc", verb: "back"}, hint{key: "ctrl+e", verb: "edit the spec", off: !canSign}, hint{key: "@", verb: "add a file"},
		hint{key: "pgup", verb: "scroll"}, hint{key: "tab", verb: "which side"}, hint{key: "ctrl+c", verb: "quit"})
}

// turn says whose turn it is in the conversation.
func (x *Model) turn(w int) []row {
	t := x.talk
	var l row
	switch t.Waiting {
	case "you":
		if t.State == m.Ready {
			l.left = []run{{"◇ ", warn}, {"ready for you to sign off, with ctrl+s", text}}
		} else {
			return nil
		}
	case "nobody":
		l.left = []run{{"✓ ", good}, {"handed to the swarm", muted}}
		if t.State == m.Withdrawn {
			l.left = []run{{"· ", faint}, {"abandoned", muted}}
		}
	default:
		if t.Blocked != "" {
			return append([]row{{left: []run{{"○ ", muted}, {"waiting for the " + t.Waiting, text}}}}, wrapped("  "+t.Blocked, w, muted)...)
		}
		l.left = []run{{"● ", blue}, {"the " + t.Waiting + " ", strong}, {"is " + doing(t.Doing), text}}
		if first, _, _ := strings.Cut(t.Doing, " "); t.Doing != "" && !strings.HasSuffix(first, "ing") {
			l.left[2].s = "is at work"
		}
	}
	return []row{l}
}

func (x *Model) drawDraft(c *canvas, r rect) {
	if x.talk == nil || x.talk.Draft == nil {
		c.heading(r.x, r.y, r.w, "Spec", "")
		c.text(r.x, r.y+1, r.w, "It takes shape here.", faint)
		return
	}
	d := x.talk.Draft
	note := count(len(d.Spec.Requirements), "requirement")
	if x.onSpec {
		note += ", scrolling"
	}
	c.heading(r.x, r.y, r.w, "Spec", note)
	old := map[int]string{}
	if x.seen != nil {
		for _, q := range x.seen.Requirements {
			old[q.Number] = q.Text
		}
	}
	rows := append(wrapped(d.Spec.Title, r.w, strong), row{})
	for _, q := range d.Spec.Requirements {
		was, known := old[q.Number]
		mark := run{}
		if x.seen != nil && !known {
			mark = run{"new", blue}
		} else if known && was != q.Text {
			mark = run{"changed", blue}
		}
		st := text
		for i, l := range wrap(q.Text, r.w-4) {
			number := "    "
			if i == 0 {
				number = fmt.Sprintf("%2d  ", q.Number)
			}
			rows = append(rows, row{left: []run{{number, faint}, {l, st}}})
		}
		if mark.s != "" {
			rows = append(rows, row{left: []run{{"    ", faint}, mark}})
		}
	}
	section := func(title string, body []row) {
		if len(body) > 0 {
			rows = append(append(rows, row{}, plain(title, strong)), body...)
		}
	}
	var found []row
	for _, f := range d.Findings {
		at := "the whole"
		if f.Requirement > 0 {
			at = fmt.Sprint(f.Requirement)
		}
		found = append(found, wrapped(at+": "+f.Problem, r.w, text)...)
	}
	if d.Read && len(d.Findings) == 0 {
		found = []row{{left: []run{{"✓ ", good}, {"nothing is unclear", muted}}}}
	}
	section("Auditor", found)
	section("Left out", wrapped(d.Spec.OutOfScope, r.w, muted))
	var assumed []row
	for _, a := range d.Spec.Assumptions {
		assumed = append(assumed, wrapped("· "+a, r.w, muted)...)
	}
	section("Assumed", assumed)
	room := r.h - 1
	x.specUp = max(0, min(x.specUp, len(rows)-room))
	c.rows(rect{r.x, r.y + 1, r.w, room}, rows, x.specUp)
	if len(rows)-room > x.specUp {
		c.right(r.x+r.w, r.y+r.h-1, run{" more below", faint})
	}
}

func (d *dialog) draw(c *canvas) {
	w := min(62, c.w-4)
	in := w - 4
	h := len(d.body) + len(d.items) + 2*len(d.fields) + 4
	if len(d.body) > 0 && len(d.items)+len(d.fields) > 0 {
		h++
	}
	if d.bad != "" {
		h++
	}
	h = min(h, c.h-2)
	r := rect{(c.w - w) / 2, max(0, (c.h-h)/2), w, h}
	for i := range c.cells { // what is behind it steps back
		c.cells[i].st.fg, c.cells[i].st.bold = fgBorder, false
	}
	c.clear(r)
	c.box(r, d.title, style{fg: fgFocus}, strong)
	y := r.y + 1
	for _, l := range d.body {
		if y >= r.y+h-2 {
			break
		}
		c.row(r.x+2, y, in, l)
		y++
	}
	if len(d.body) > 0 && len(d.items)+len(d.fields) > 0 {
		y++
	}
	room := r.y + h - 2 - y
	from := max(0, d.at-room+1)
	for i := from; i < min(len(d.items), from+room); i++ {
		st := text
		if i == d.at {
			c.fill(rect{r.x + 1, y, w - 2, 1}, bgSelect)
			st = strong
		}
		c.text(r.x+2, y, in, d.items[i], st)
		y++
	}
	for i := range d.fields {
		c.text(r.x+2, y, 9, d.labels[i], muted)
		c.fill(rect{r.x + 11, y, in - 9, 1}, bgSurface)
		d.fields[i].draw(c, rect{r.x + 12, y, in - 11, 1}, i == d.at, "")
		y += 2
	}
	if d.bad != "" {
		c.text(r.x+2, y, in, d.bad, warn)
	}
	hints := slices.Clone(d.hints)
	if d.done != nil && (len(d.items) > 0 || len(d.fields) > 0) {
		hints = append([]run{{"enter", accent}, {" " + d.verb + "  ", muted}}, hints...)
	}
	c.runs(r.x+2, r.y+h-2, in, append(hints, run{"esc", accent}, run{" close", muted})...)
}

func help() *dialog {
	d := &dialog{title: "Keys"}
	for _, k := range [][2]string{{"↑↓←→ or hjkl", "move"}, {"tab", "from the desks to the queue, to what is for you"}, {"enter", "open what is selected"}, {"esc", "go back"},
		{"n", "give it a new spec"}, {"a", "answer what waits for you"}, {"p", "projects; c there creates one"}, {"pgup pgdn", "scroll"}, {"", ""},
		{"on a piece", ""}, {"enter", "read the tests of a requirement"}, {"d", "read the code changes"}, {"g", "give advice, if it is stuck"}, {"", ""},
		{"on a spec", ""}, {"ctrl+s", "sign it off, which starts the swarm"}, {"ctrl+e", "edit it yourself"}, {"ctrl+x", "abandon it"}, {"alt+enter", "a new line"}, {"tab", "scroll the other side"}} {
		st := accent
		if k[1] == "" {
			st = strong
		}
		d.body = append(d.body, row{left: []run{{fmt.Sprintf("%-14s", k[0]), st}, {k[1], text}}})
	}
	return d
}
