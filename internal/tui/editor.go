package tui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// editor is a small text field. It can hold several lines.
type editor struct {
	text []rune
	at   int // the cursor is before this one
}

func (e *editor) String() string { return string(e.text) }

func (e *editor) set(s string) { e.text = []rune(s); e.at = len(e.text) }

func (e *editor) insert(s string) {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	var in []rune
	for _, r := range s {
		if r == '\n' || r == '\t' || (!unicode.IsControl(r) && r != utf8.RuneError) {
			in = append(in, r)
		}
	}
	e.text = append(e.text[:e.at:e.at], append(in, e.text[e.at:]...)...)
	e.at += len(in)
}

func (e *editor) cut(from, to int) {
	e.text = append(e.text[:from:from], e.text[to:]...)
	e.at = from
}

func (e *editor) lineStart() int {
	i := e.at
	for i > 0 && e.text[i-1] != '\n' {
		i--
	}
	return i
}

func (e *editor) lineEnd() int {
	i := e.at
	for i < len(e.text) && e.text[i] != '\n' {
		i++
	}
	return i
}

func (e *editor) wordStart() int {
	i := e.at
	for i > 0 && unicode.IsSpace(e.text[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(e.text[i-1]) {
		i--
	}
	return i
}

// key edits the text, and reports whether the key meant anything here.
func (e *editor) key(k tea.KeyPressMsg) bool {
	switch k.String() {
	case "backspace":
		if e.at > 0 {
			e.cut(e.at-1, e.at)
		}
	case "delete":
		if e.at < len(e.text) {
			e.cut(e.at, e.at+1)
		}
	case "ctrl+w", "alt+backspace":
		e.cut(e.wordStart(), e.at)
	case "ctrl+u":
		e.cut(e.lineStart(), e.at)
	case "ctrl+k":
		e.cut(e.at, e.lineEnd())
	case "left":
		e.at = max(e.at-1, 0)
	case "right":
		e.at = min(e.at+1, len(e.text))
	case "ctrl+left", "alt+left":
		e.at = e.wordStart()
	case "home", "ctrl+a":
		e.at = e.lineStart()
	case "end":
		e.at = e.lineEnd()
	case "up":
		col := e.at - e.lineStart()
		if e.at = e.lineStart(); e.at > 0 {
			e.at--
			e.at = min(e.lineStart()+col, e.at)
		}
	case "down":
		col := e.at - e.lineStart()
		if e.at = e.lineEnd(); e.at < len(e.text) {
			e.at++
			e.at = min(e.at+col, e.lineEnd())
		}
	case "shift+enter", "alt+enter", "ctrl+j":
		e.insert("\n")
	default:
		if k.Text == "" {
			return false
		}
		e.insert(k.Text)
	}
	return true
}

// lines lays the text out in lines of w cells, and says where the cursor is.
func (e *editor) lines(w int) (out []string, x, y int) {
	var b strings.Builder
	n := 0
	next := func() { out = append(out, b.String()); b.Reset(); n = 0 }
	for i, r := range e.text {
		if i == e.at {
			x, y = n, len(out)
		}
		if r == '\n' {
			next()
			continue
		}
		s := string(r)
		if r == '\t' {
			s = " "
		}
		k := ansi.StringWidthWc(s)
		if n+k > w {
			next()
			if i == e.at {
				x, y = 0, len(out)
			}
		}
		b.WriteString(s)
		n += k
	}
	if e.at == len(e.text) {
		if n >= w {
			next()
		}
		x, y = n, len(out)
	}
	out = append(out, b.String())
	return
}

// draw shows the part of the text around the cursor.
func (e *editor) draw(c *canvas, r rect, focus bool, hint string) {
	if len(e.text) == 0 {
		if focus {
			c.set(r.x, r.y, " ", style{bg: bgCursor})
		}
		c.text(r.x+2, r.y, r.w-2, hint, faint)
		return
	}
	ls, x, y := e.lines(r.w)
	from := max(0, min(y-r.h+1, len(ls)-r.h))
	for i := 0; i < r.h && from+i < len(ls); i++ {
		c.text(r.x, r.y+i, r.w, ls[from+i], text)
	}
	if focus && y >= from && y < from+r.h {
		under := " "
		if cx, cy := r.x+x, r.y+y-from; cx < c.w && cy < c.h {
			if s := c.cells[cy*c.w+cx].s; s != "" {
				under = s
			}
			c.set(cx, cy, under, style{fg: bgBase, bg: bgCursor})
		}
	}
}
