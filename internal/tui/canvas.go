package tui

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

type color uint32 // 0xRRGGBB; 0 means whatever is there already

// The colours are Catppuccin Mocha, named after what they are for.
const (
	bgBase    color = 0x1e1e2e
	bgBar     color = 0x181825
	bgSurface color = 0x313244
	bgSelect  color = 0x3b3d4f
	fgText    color = 0xcdd6f4
	fgMuted   color = 0xa6adc8
	fgFaint   color = 0x7f849c
	fgBorder  color = 0x6c7086
	fgFocus   color = 0xb4befe
	fgAccent  color = 0x89b4fa
	fgPlanner color = 0xcba6f7
	fgGood    color = 0xa6e3a1
	fgWarn    color = 0xf9e2af
	fgBad     color = 0xf38ba8
	bgCursor  color = 0xf5e0dc
)

type style struct {
	fg, bg color
	bold   bool
}

func (s style) on(bg color) style { s.bg = bg; return s }

var (
	text   = style{fg: fgText}
	strong = style{fg: fgText, bold: true}
	muted  = style{fg: fgMuted}
	faint  = style{fg: fgFaint}
	accent = style{fg: fgAccent, bold: true}
	blue   = style{fg: fgAccent}
	good   = style{fg: fgGood}
	warn   = style{fg: fgWarn}
	bad    = style{fg: fgBad}
	line   = style{fg: fgBorder}
)

type run struct {
	s  string
	st style
}

// row is one row of text, with something at its right end.
type row struct {
	left, right []run
	bg          color
}

func plain(s string, st style) row { return row{left: []run{{s, st}}} }

type rect struct{ x, y, w, h int }

type cell struct {
	s  string // "" for the second half of a wide character
	st style
}

// canvas is a screen of exactly w by h cells. Widths are counted as most terminals
// do it, one character at a time. Writing outside it does nothing.
type canvas struct {
	w, h  int
	cells []cell
}

func newCanvas(w, h int) *canvas {
	c := &canvas{w: w, h: h, cells: make([]cell, w*h)}
	c.clear(rect{0, 0, w, h})
	return c
}

func (c *canvas) clear(r rect) {
	for y := r.y; y < r.y+r.h; y++ {
		for x := r.x; x < r.x+r.w; x++ {
			c.set(x, y, " ", style{fg: fgText, bg: bgBase})
		}
	}
}

func (c *canvas) set(x, y int, s string, st style) {
	if x < 0 || y < 0 || x >= c.w || y >= c.h {
		return
	}
	p := &c.cells[y*c.w+x]
	// Half of a wide character cannot stay behind.
	if p.s == "" && s != "" && x > 0 {
		c.cells[y*c.w+x-1].s = " "
	}
	if x+1 < c.w && c.cells[y*c.w+x+1].s == "" {
		c.cells[y*c.w+x+1].s = " "
	}
	if st.bg == 0 {
		st.bg = p.st.bg
	}
	if st.fg == 0 {
		st.fg = p.st.fg
	}
	*p = cell{s, st}
}

func (c *canvas) fill(r rect, bg color) {
	for y := max(r.y, 0); y < min(r.y+r.h, c.h); y++ {
		for x := max(r.x, 0); x < min(r.x+r.w, c.w); x++ {
			c.cells[y*c.w+x].st.bg = bg
		}
	}
}

// clean makes text from agents and files safe to draw: no control characters, and
// nothing that changes the direction of what follows.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return ' '
		case unicode.IsControl(r), r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)
}

// text draws s from x, in at most w cells, and returns the cell after it.
func (c *canvas) text(x, y, w int, s string, st style) int {
	s = clean(s)
	w = min(w, c.w-x)
	if w <= 0 {
		return x
	}
	if ansi.StringWidthWc(s) > w {
		s = ansi.TruncateWc(s, w, "⋯")
	}
	for s != "" {
		g, n := ansi.FirstGraphemeCluster(s, ansi.WcWidth)
		if g == "" {
			break
		}
		s = s[len(g):]
		if n == 0 {
			continue
		}
		c.set(x, y, g, st)
		for i := 1; i < n; i++ {
			c.set(x+i, y, "", st)
		}
		x += n
	}
	return x
}

func (c *canvas) runs(x, y, w int, rs ...run) int {
	end := x + w
	for _, r := range rs {
		x = c.text(x, y, end-x, r.s, r.st)
	}
	return x
}

func size(rs []run) (n int) {
	for _, r := range rs {
		n += ansi.StringWidthWc(clean(r.s))
	}
	return
}

// right draws runs that end just before x, and returns where they start.
func (c *canvas) right(x, y int, rs ...run) int {
	from := x - size(rs)
	c.runs(from, y, x-from, rs...)
	return from
}

// row draws a row across r's width.
func (c *canvas) row(x, y, w int, r row) {
	if r.bg != 0 {
		c.fill(rect{x, y, w, 1}, r.bg)
	}
	if len(r.right) > 0 {
		w = c.right(x+w, y, r.right...) - x - 1
	}
	c.runs(x, y, w, r.left...)
}

// rows draws rows from the one numbered from, as many as fit.
func (c *canvas) rows(r rect, rs []row, from int) {
	for i := 0; i < r.h && from+i < len(rs); i++ {
		if from+i >= 0 {
			c.row(r.x, r.y+i, r.w, rs[from+i])
		}
	}
}

func (c *canvas) hline(x, y, w int, st style) {
	for i := range max(w, 0) {
		c.set(x+i, y, "─", st)
	}
}

func (c *canvas) vline(x, y, h int) {
	for i := range max(h, 0) {
		c.set(x, y+i, "│", line)
	}
}

// heading draws a title with a rule after it.
func (c *canvas) heading(x, y, w int, title, note string) {
	e := c.text(x, y, w, title, strong)
	if note != "" {
		e = c.text(e+1, y, x+w-e-1, note, muted)
	}
	c.hline(e+1, y, x+w-e-1, line)
}

func (c *canvas) box(r rect, title string, border, titled style) {
	c.hline(r.x+1, r.y, r.w-2, border)
	c.hline(r.x+1, r.y+r.h-1, r.w-2, border)
	for y := r.y + 1; y < r.y+r.h-1; y++ {
		c.set(r.x, y, "│", border)
		c.set(r.x+r.w-1, y, "│", border)
	}
	for _, k := range []struct {
		x, y int
		s    string
	}{{r.x, r.y, "╭"}, {r.x + r.w - 1, r.y, "╮"}, {r.x, r.y + r.h - 1, "╰"}, {r.x + r.w - 1, r.y + r.h - 1, "╯"}} {
		c.set(k.x, k.y, k.s, border)
	}
	if title != "" {
		c.text(r.x+2, r.y, r.w-4, " "+title+" ", titled)
	}
}

// String gives the screen as text with colours, one line for each row.
func (c *canvas) String() string {
	var b strings.Builder
	for y := range c.h {
		if y > 0 {
			b.WriteByte('\n')
		}
		var now style
		for x := range c.w {
			p := c.cells[y*c.w+x]
			if p.s == "" {
				continue
			}
			if p.st != now {
				now = p.st
				b.WriteString("\x1b[0")
				if now.bold {
					b.WriteString(";1")
				}
				fmt.Fprintf(&b, ";38;2;%d;%d;%d", now.fg>>16, now.fg>>8&255, now.fg&255)
				// The terminal is asked for the base colour. Painting it as well would leave
				// patches where there are too few colours to match it.
				if now.bg != bgBase {
					fmt.Fprintf(&b, ";48;2;%d;%d;%d", now.bg>>16, now.bg>>8&255, now.bg&255)
				}
				b.WriteByte('m')
			}
			b.WriteString(p.s)
		}
		b.WriteString("\x1b[0m")
	}
	return b.String()
}

// wrap breaks text into lines of at most w cells. Line breaks in it are kept.
func wrap(s string, w int) []string {
	if w < 1 || strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(strings.TrimRight(s, "\n "), "\t", "    "), "\n") {
		out = append(out, strings.Split(ansi.WrapWc(clean(l), w, ""), "\n")...)
	}
	return out
}

func wrapped(s string, w int, st style) (rs []row) {
	for _, l := range wrap(s, w) {
		rs = append(rs, plain(l, st))
	}
	return
}
