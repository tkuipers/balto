package store

import (
	"errors"
	"testing"
)

func TestAddAndGet(t *testing.T) {
	with(t, func(f *fx) {
		p := Project{Name: "p", CreatedAt: f.now}
		f.must(Add(f.tx, &p))
		got, err := Get[Project](f.tx, p.ID)
		f.must(err)
		// The defaults of the schema fill what was left out.
		eq(t, "name", got.Name, "p")
		eq(t, "kind", got.Kind, "toy")
		eq(t, "trunk", got.Trunk, "main")
		if _, err := Get[Project](f.tx, 99); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestAddAll(t *testing.T) {
	with(t, func(f *fx) {
		w := f.worker("w")
		f.must(AddAll(f.tx, []WorkerModel{{WorkerID: w, Position: 0, Name: "a", Family: "x", Strength: "cheap"}, {WorkerID: w, Position: 1, Name: "b", Family: "x", Strength: "strong"}}))
		f.must(AddAll[WorkerModel](f.tx, nil))
		n, err := Count[WorkerModel](f.tx, Where{"worker_id": w})
		f.must(err)
		eq(t, "models", n, 2)
	})
}

func TestFirstAndFind(t *testing.T) {
	with(t, func(f *fx) {
		_, run, piece, _, _, _ := f.basics()
		f.job(piece, "tests", 0, "ready")
		f.job(piece, "wrong_answers", 0, "done")
		last, err := First[Job](f.tx, Where{"piece_id": piece}, "id desc")
		f.must(err)
		eq(t, "last job", last.Duty, "wrong_answers")
		live, err := Find[Job](f.tx, Where{"piece_id": piece, "status": []string{"ready", "leased"}}, "id")
		f.must(err)
		eq(t, "live jobs", len(live), 2)
		eq(t, "first live", live[0].Duty, "build")
		none, err := Find[Piece](f.tx, Where{"run_id": run, "parent_id": nil, "kind": "piece"})
		f.must(err)
		eq(t, "pieces", len(none), 0)
		if _, err := First[Job](f.tx, Where{"duty": "nothing"}); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestCountAndExists(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		n, err := Count[Job](f.tx, Where{"piece_id": piece})
		f.must(err)
		eq(t, "jobs", n, 1)
		yes, err := Exists[Job](f.tx, Where{"duty": "build"})
		f.must(err)
		no, err := Exists[Job](f.tx, Where{"duty": "audit"})
		f.must(err)
		if !yes || no {
			t.Fatal(yes, no)
		}
	})
}

func TestSet(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		f.must(Set[Piece](f.tx, piece, Fields{"guidance": "g", "failed": Map[int]{"impl": 2}, "judges_ok": List[int]{3}, "plan_id": nil}))
		p, err := Get[Piece](f.tx, piece)
		f.must(err)
		eq(t, "guidance", p.Guidance, "g")
		eq(t, "failed", p.Failed["impl"], 2)
		same(t, "judges", p.JudgesOK, []int{3})
		if err := Set[Piece](f.tx, 99, Fields{"guidance": "g"}); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestSetWhere(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		f.job(piece, "tests", 0, "ready")
		n, err := SetWhere[Job](f.tx, Where{"piece_id": piece, "status": "ready"}, Fields{"status": "cancelled"})
		f.must(err)
		eq(t, "changed", n, 1)
		if _, err := SetWhere[Job](f.tx, Where{}, Fields{"status": "cancelled"}); err == nil {
			t.Fatal("changed every row")
		}
	})
}

func TestDelete(t *testing.T) {
	with(t, func(f *fx) {
		w := f.worker("w")
		f.add(&WorkerCan{WorkerID: w, Kind: "toy"})
		f.add(&WorkerCan{WorkerID: w, Kind: "code"})
		n, err := Delete[WorkerCan](f.tx, Where{"worker_id": w, "kind": "code"})
		f.must(err)
		eq(t, "deleted", n, 1)
		if _, err := Delete[WorkerCan](f.tx, Where{}); err == nil {
			t.Fatal("deleted every row")
		}
	})
}

func TestIsConflict(t *testing.T) {
	with(t, func(f *fx) {
		f.project("p")
		err := Add(f.tx, &Project{Name: "p", CreatedAt: f.now})
		if !IsConflict(err) || IsConflict(nil) || IsConflict(errors.New("x")) {
			t.Fatal(err)
		}
	})
}

func TestUnchecked(t *testing.T) {
	with(t, func(f *fx) {
		_, run, _, _, _, _ := f.basics()
		goal := f.piece(run, "goal", "designing")
		if err := Set[Piece](f.tx, goal, Fields{"depth": 3}); err == nil {
			t.Fatal("a goal went below another")
		}
		f.must(Unchecked(f.tx, func() error { return Set[Piece](f.tx, goal, Fields{"depth": 3}) }))
		if err := Set[Piece](f.tx, goal, Fields{"depth": 4}); err == nil {
			t.Fatal("the checks stayed off")
		}
	})
}
