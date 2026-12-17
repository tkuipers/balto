package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	m "balto/internal/machine"
)

// Limits on splitting (starting values).
const (
	maxRounds = 3  // how often one piece may be split
	maxDepth  = 12 // how deep splits may go below the goal
)

// SplitPiece is one of the smaller pieces of a split.
type SplitPiece struct {
	Title        string        `json:"title"`
	Requirements []Requirement `json:"requirements"`
	OutOfScope   string        `json:"out_of_scope,omitempty"`
	After        []int         `json:"after,omitempty"` // the numbers of earlier pieces that it needs
}

// Cover says what meets one requirement of the piece that is split.
type Cover struct {
	Requirement int   `json:"requirement"`
	Pieces      []int `json:"pieces,omitempty"`
	Finish      bool  `json:"finish,omitempty"` // finishing the piece itself meets it
}

type Split struct {
	Reason string       `json:"reason"`
	Pieces []SplitPiece `json:"pieces"`
	Cover  []Cover      `json:"cover"`
	Finish string       `json:"finish"` // what is left to do once the pieces have landed
}

// PieceInfo is what others may know of a piece: what it is for, and once it is
// accepted, its interface and description.
type PieceInfo struct {
	Piece       int64   `json:"piece"`
	Position    int     `json:"position,omitempty"`
	Title       string  `json:"title"`
	State       m.State `json:"state"`
	Interface   string  `json:"interface,omitempty"`
	Summary     string  `json:"summary,omitempty"`
	Description string  `json:"description,omitempty"`
}

func pieceInfo(ctx context.Context, tx pgx.Tx, where string, arg int64) ([]PieceInfo, error) {
	rows, err := tx.Query(ctx, `select p.id, coalesce(p.position, 0), `+titled+`, p.state, coalesce(l.interface, ''), coalesce(d.summary, ''), coalesce(d.body, '')
		from pieces p left join plans l on l.id = p.plan_id and p.state = 'accepted'
		left join descriptions d on d.id = p.description_id and p.state = 'accepted'
		where `+where+` order by p.id`, arg)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[PieceInfo])
}

// lastSplit returns the split of a piece that was approved last, if any.
func lastSplit(ctx context.Context, tx pgx.Tx, piece int64) (*Split, error) {
	var b []byte
	err := tx.QueryRow(ctx, `select l.split from plans l where l.piece_id = $1 and l.split is not null
		and exists (select from verdicts v where v.plan_id = l.id and v.duty = 'plan_review' and v.passed) order by l.id desc limit 1`, piece).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	sp := &Split{}
	return sp, json.Unmarshal(b, sp)
}

// planSplit returns the split that a plan makes, or nil for an ordinary plan.
func planSplit(ctx context.Context, tx pgx.Tx, plan *int64) (*Split, error) {
	var b []byte
	if err := tx.QueryRow(ctx, "select split from plans where id = $1", plan).Scan(&b); err != nil || b == nil {
		return nil, err
	}
	sp := &Split{}
	return sp, json.Unmarshal(b, sp)
}

// rounds counts how often a piece has been split since its spec last changed.
func rounds(ctx context.Context, tx pgx.Tx, piece int64) (n int, err error) {
	err = tx.QueryRow(ctx, `select count(*) from transitions where piece_id = $1 and to_state = 'waiting' and from_state <> 'waiting'
		and id > coalesce((select max(id) from transitions where piece_id = $1 and event = 'spec_changed'), 0)`, piece).Scan(&n)
	return
}

func (c *call) submitSplit(ctx context.Context, args json.RawMessage) (any, error) {
	var in Split
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if strings.TrimSpace(in.Reason) == "" {
		return nil, refuse("bad_split", "say why this piece is too large for one agent, or how it has already failed as one")
	}
	if len(in.Pieces) < 2 {
		return nil, refuse("bad_split", "a split needs at least two pieces")
	}
	if e := tooLong("the reason and what is left to finish", in.Reason+" "+in.Finish, planWords); e != nil {
		return nil, e
	}
	if c.p.Depth >= maxDepth {
		return nil, refuse("too_deep", "this piece is already %d splits below the goal, and may not be split further", c.p.Depth)
	}
	if n, err := rounds(ctx, c.tx, c.p.ID); err != nil {
		return nil, err
	} else if n >= maxRounds {
		return nil, refuse("split_limit", "this piece has been split %d times already; finish it with submit_plan", n)
	}
	for i, x := range in.Pieces {
		sp := Spec{Title: x.Title, Requirements: x.Requirements, OutOfScope: x.OutOfScope}
		if e := checkSpec(sp); e != nil {
			return nil, refuse("bad_split", "piece %d: %s", i+1, e.Message)
		}
		text := sp.Title + " " + sp.OutOfScope
		for _, r := range sp.Requirements {
			text += " " + r.Text
		}
		if e := tooLong(fmt.Sprintf("the spec of piece %d", i+1), text, specWords); e != nil {
			return nil, e
		}
		for _, a := range x.After {
			if a < 1 || a > i {
				return nil, refuse("bad_split", "piece %d cannot come after piece %d; a piece can wait only for earlier ones", i+1, a)
			}
		}
	}
	parent, err := c.s.spec(ctx, c.tx, c.p.SpecID)
	if err != nil {
		return nil, err
	}
	met := map[int]bool{}
	named := make([]int, len(in.Pieces)) // how many requirements each piece is named for
	for _, cv := range in.Cover {
		if !slices.ContainsFunc(parent.Requirements, func(r Requirement) bool { return r.Number == cv.Requirement }) {
			return nil, refuse("bad_split", "there is no requirement %d", cv.Requirement)
		}
		if met[cv.Requirement] {
			return nil, refuse("bad_split", "requirement %d is listed twice in cover", cv.Requirement)
		}
		met[cv.Requirement] = len(cv.Pieces) > 0 || cv.Finish
		seen := map[int]bool{}
		for _, n := range cv.Pieces {
			if n < 1 || n > len(in.Pieces) {
				return nil, refuse("bad_split", "requirement %d: there is no piece %d", cv.Requirement, n)
			}
			if !seen[n] {
				seen[n] = true
				named[n-1]++
			}
		}
	}
	for _, r := range parent.Requirements {
		if !met[r.Number] {
			return nil, refuse("not_covered", "requirement %d is met by no piece, nor by finishing this one", r.Number)
		}
	}
	for i, n := range named {
		if n == 0 {
			return nil, refuse("bad_split", "piece %d meets no requirement of this one", i+1)
		}
		if n == len(parent.Requirements) && n > 1 {
			return nil, refuse("bad_split", "piece %d is named for every requirement, so it is as large as this one", i+1)
		}
	}
	var id int64
	if err := c.tx.QueryRow(ctx, `insert into plans (piece_id, attempt_id, interface, approach, constraints, split) values ($1, $2, '', '', '', $3) returning id`,
		c.p.ID, c.a.ID, in).Scan(&id); err != nil {
		return nil, err
	}
	return none{}, c.apply(ctx, m.PlanSubmitted, id, "")
}

// makePieces creates the pieces of an approved split. Each starts when the pieces it comes after are accepted.
func (c *call) makePieces(ctx context.Context, sp *Split) error {
	var last int
	if err := c.tx.QueryRow(ctx, "select coalesce(max(position), 0) from pieces where parent_id = $1", c.p.ID).Scan(&last); err != nil {
		return err
	}
	made := []int64{}
	for i, x := range sp.Pieces {
		var id int64
		if err := c.tx.QueryRow(ctx, `insert into pieces (run_id, kind, parent_id, position, depth, created_at) values ($1, 'piece', $2, $3, $4, $5) returning id`,
			c.p.RunID, c.p.ID, last+i+1, c.p.Depth+1, c.s.now()).Scan(&id); err != nil {
			return err
		}
		if _, _, err := c.s.saveSpec(ctx, c.tx, id, Spec{Title: x.Title, Requirements: x.Requirements, OutOfScope: x.OutOfScope}, "server", &c.p.SpecID); err != nil {
			return err
		}
		for _, a := range x.After {
			if _, err := c.tx.Exec(ctx, "insert into piece_after values ($1, $2) on conflict do nothing", id, made[a-1]); err != nil {
				return err
			}
		}
		made = append(made, id)
		q, err := engine.Lock(ctx, c.tx, id, false)
		if err != nil {
			return err
		}
		if err := engine.Apply(ctx, c.tx, q, engine.Change{Event: m.Event{Kind: m.Created}, Reason: fmt.Sprintf("split from piece %d", c.p.ID)}, c.s.now()); err != nil {
			return err
		}
	}
	return nil
}

// withdrawBelow withdraws every piece below this one that is not accepted yet.
func (s *Server) withdrawBelow(ctx context.Context, tx pgx.Tx, piece int64, kind m.Kind, reason string) error {
	below, err := ids(ctx, tx, `with recursive below as (select id from pieces where parent_id = $1
			union all select p.id from pieces p join below b on p.parent_id = b.id)
		select b.id from below b join pieces p on p.id = b.id where p.state not in ('accepted', 'withdrawn') order by b.id`, piece)
	if err != nil {
		return err
	}
	for _, id := range below {
		p, err := engine.Lock(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if err := engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: kind}, Reason: reason}, s.now()); err != nil {
			return err
		}
	}
	return nil
}

// TreeLine is one piece of a run, with its place among the others.
type TreeLine struct {
	Piece    int64   `json:"piece"`
	Parent   *int64  `json:"parent,omitempty"`
	Depth    int     `json:"depth"`
	Position int     `json:"position,omitempty"`
	Title    string  `json:"title"`
	State    m.State `json:"state"`
	After    []int64 `json:"after,omitempty"` // the pieces it comes after
}

func treeLines(ctx context.Context, tx pgx.Tx, where string, arg int64) ([]TreeLine, error) {
	rows, err := tx.Query(ctx, `select p.id, p.parent_id, p.depth, coalesce(p.position, 0), `+titled+`, p.state,
			coalesce((select array_agg(after_id order by after_id) from piece_after where piece_id = p.id), '{}')
		from pieces p where `+where+` order by p.id`, arg)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TreeLine])
}

// Tree lists every piece of a run, each followed by its own pieces.
func (s *Server) Tree(ctx context.Context, run int64) (lines []TreeLine, err error) {
	err = s.db.Tx(ctx, "tree", func(tx pgx.Tx) error {
		all, err := treeLines(ctx, tx, "p.run_id = $1 and p.kind <> 'plan'", run)
		if err != nil {
			return err
		}
		if len(all) == 0 {
			return refuse("not_found", "run %d has no pieces", run)
		}
		lines = []TreeLine{}
		var add func(parent *int64)
		add = func(parent *int64) {
			for _, l := range all {
				if (l.Parent == nil) == (parent == nil) && (parent == nil || *l.Parent == *parent) {
					lines = append(lines, l)
					add(&l.Piece)
				}
			}
		}
		add(nil)
		return nil
	})
	return
}
