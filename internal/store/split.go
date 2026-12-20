package store

import (
	"fmt"
	"slices"
)

// Splits counts how often a piece has been split since its spec last changed.
func Splits(tx *Tx, piece int64) (int, error) {
	return value[int](tx, `select count(*) from transitions where piece_id = ? and to_state = 'waiting' and from_state <> 'waiting'
		and id > coalesce((select max(id) from transitions where piece_id = ? and event = 'spec_changed'), 0)`, piece, piece)
}

// LastPosition returns the place of a piece's last piece among them, or 0.
func LastPosition(tx *Tx, parent int64) (int, error) {
	return value[int](tx, "select coalesce(max(position), 0) from pieces where parent_id = ?", parent)
}

// AddAfter makes a piece wait for another, unless it already does.
func AddAfter(tx *Tx, piece, after int64) error {
	_, err := tx.exec("insert into piece_after (piece_id, after_id) values (?, ?) on conflict do nothing", piece, after)
	return err
}

// Below lists every piece below this one, at any depth, that is not accepted or withdrawn.
func Below(tx *Tx, piece int64) ([]int64, error) {
	return list[int64](tx, `with recursive below as (select id from pieces where parent_id = ?
			union all select p.id from pieces p join below b on p.parent_id = b.id)
		select b.id from below b join pieces p on p.id = b.id where p.state not in ('accepted', 'withdrawn') order by b.id`, piece)
}

// openStates are the states of pieces that are neither accepted nor withdrawn.
var openStates = []string{"", "talking", "checking_spec", "ready", "analysing", "handed_off", "designing", "building", "testing",
	"arbitration", "breaking", "auditing", "describing", "landing", "waiting", "vetting", "flagged", "preparing", "proving", "stuck"}

// SplitProblems lists every broken rule of splitting in the database. The random
// runs check it after every step, so it reads only the pieces that are still
// open, and what they touch, and works out the rules in Go.
func SplitProblems(tx *Tx) ([]string, error) {
	type piece struct {
		ID, Run     int64
		Parent      *int64
		Kind, State string
	}
	open, err := list[piece](tx, "select id, run_id, parent_id, kind, state from pieces where state in ? order by id", openStates)
	if err != nil {
		return nil, err
	}
	var ids, parents, waiting []int64
	for _, p := range open {
		ids = append(ids, p.ID)
		if p.Parent != nil {
			parents = append(parents, *p.Parent)
		}
		if p.State == "waiting" {
			waiting = append(waiting, p.ID)
		}
	}
	state := map[int64]string{}
	above, err := list[piece](tx, "select id, run_id, parent_id, kind, state from pieces where id in ?", parents)
	if err != nil {
		return nil, err
	}
	for _, p := range slices.Concat(above, open) {
		state[p.ID] = p.State
	}
	// The pieces of waiting pieces, open or not.
	below, err := list[piece](tx, "select id, run_id, parent_id, kind, state from pieces where parent_id in ?", waiting)
	if err != nil {
		return nil, err
	}
	after, err := list[struct {
		PieceID, AfterID int64
		State            string
	}](tx, "select a.piece_id, a.after_id, b.state from piece_after a join pieces b on b.id = a.after_id where a.piece_id in ? order by a.piece_id, a.after_id", ids)
	if err != nil {
		return nil, err
	}
	busy, err := list[int64](tx, "select distinct piece_id from jobs where status in ('ready', 'leased')")
	if err != nil {
		return nil, err
	}
	early, err := list[int64](tx, `select r.id from runs r join pieces g on g.run_id = r.id and g.kind = 'goal'
		where r.status = 'finished' and g.state <> 'accepted' order by r.id, g.id`)
	if err != nil {
		return nil, err
	}
	working := map[int64]bool{}
	for _, id := range busy {
		working[id] = true
	}
	// Each rule in turn, as the one query that this replaced listed them.
	var bad []string
	for _, c := range open {
		if c.Parent != nil && state[*c.Parent] != "waiting" {
			bad = append(bad, fmt.Sprintf("piece %d is %s while its piece %d is %s", *c.Parent, state[*c.Parent], c.ID, c.State))
		}
	}
	waitsFor := map[int64]bool{}
	for _, a := range after {
		if a.State != "accepted" {
			waitsFor[a.PieceID] = true
			if working[a.PieceID] {
				bad = append(bad, fmt.Sprintf("piece %d has a job while it waits for piece %d", a.PieceID, a.AfterID))
			}
		}
	}
	for _, w := range waiting {
		if !slices.ContainsFunc(below, func(c piece) bool { return *c.Parent == w && c.State != "accepted" && c.State != "withdrawn" }) {
			bad = append(bad, fmt.Sprintf("piece %d waits, but none of its pieces is open", w))
		}
	}
	for _, p := range open {
		if p.State == "designing" && !working[p.ID] && !waitsFor[p.ID] {
			bad = append(bad, fmt.Sprintf("piece %d is designing with no job and nothing to wait for", p.ID))
		}
	}
	for _, r := range early {
		bad = append(bad, fmt.Sprintf("run %d finished before its goal", r))
	}
	return bad, nil
}
