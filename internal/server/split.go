package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/store"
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
type PieceInfo = store.PieceInfo

// lastSplit returns the split of a piece that was approved last, if any.
func lastSplit(ctx context.Context, tx *store.Tx, piece int64) (*Split, error) {
	b, err := store.LastSplit(tx, piece)
	if err != nil || b == nil {
		return nil, err
	}
	sp := &Split{}
	return sp, json.Unmarshal(b, sp)
}

// planSplit returns the split that a plan makes, or nil for an ordinary plan.
func planSplit(ctx context.Context, tx *store.Tx, plan *int64) (*Split, error) {
	if plan == nil {
		return nil, store.ErrNotFound
	}
	l, err := store.Get[store.Plan](tx, *plan)
	if err != nil || l.Split == nil {
		return nil, err
	}
	sp := &Split{}
	return sp, json.Unmarshal(l.Split, sp)
}

// rounds counts how often a piece has been split since its spec last changed.
func rounds(ctx context.Context, tx *store.Tx, piece int64) (int, error) {
	return store.Splits(tx, piece)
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
	split, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	l := store.Plan{PieceID: c.p.ID, AttemptID: c.a.ID, Split: split}
	if err := store.Add(c.tx, &l); err != nil {
		return nil, err
	}
	return none{}, c.apply(ctx, m.PlanSubmitted, l.ID, "")
}

// makePieces creates the pieces of an approved split. Each starts when the pieces it comes after are accepted.
func (c *call) makePieces(ctx context.Context, sp *Split) error {
	last, err := store.LastPosition(c.tx, c.p.ID)
	if err != nil {
		return err
	}
	made := []int64{}
	for i, x := range sp.Pieces {
		at := last + i + 1
		row := store.Piece{RunID: c.p.RunID, Kind: "piece", ParentID: &c.p.ID, Position: &at, Depth: c.p.Depth + 1, CreatedAt: c.s.now()}
		if err := store.Add(c.tx, &row); err != nil {
			return err
		}
		id := row.ID
		if _, _, err := c.s.saveSpec(ctx, c.tx, id, Spec{Title: x.Title, Requirements: x.Requirements, OutOfScope: x.OutOfScope}, "server", &c.p.SpecID); err != nil {
			return err
		}
		for _, a := range x.After {
			if err := store.AddAfter(c.tx, id, made[a-1]); err != nil {
				return err
			}
		}
		made = append(made, id)
		q, err := engine.Lock(c.tx, id)
		if err != nil {
			return err
		}
		if err := engine.Apply(c.tx, q, engine.Change{Event: m.Event{Kind: m.Created}, Reason: fmt.Sprintf("split from piece %d", c.p.ID)}, c.s.now()); err != nil {
			return err
		}
	}
	return nil
}

// withdrawBelow withdraws every piece below this one that is not accepted yet.
func (s *Server) withdrawBelow(ctx context.Context, tx *store.Tx, piece int64, kind m.Kind, reason string) error {
	below, err := store.Below(tx, piece)
	if err != nil {
		return err
	}
	for _, id := range below {
		p, err := engine.Lock(tx, id)
		if err != nil {
			return err
		}
		if err := engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: kind}, Reason: reason}, s.now()); err != nil {
			return err
		}
	}
	return nil
}

// TreeLine is one piece of a run, with its place among the others.
type TreeLine = store.TreeLine

// Tree lists every piece of a run, each followed by its own pieces.
func (s *Server) Tree(ctx context.Context, run int64) (lines []TreeLine, err error) {
	err = s.db.Read(ctx, func(tx *store.Tx) error {
		all, err := store.TreeOfRun(tx, run)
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
