package server

import (
	"balto/internal/store"
	"context"
)

type (
	UsageLine  = store.UsageLine
	LimitLine  = store.LimitLine
	BudgetLine = store.BudgetLine
)

type Usage struct {
	Budgets []BudgetLine `json:"budgets"`
	Lines   []UsageLine  `json:"lines"`
	Limits  []LimitLine  `json:"limits"`
}

func (s *Server) Usage(ctx context.Context) (u Usage, err error) {
	err = s.db.Read(ctx, func(tx *store.Tx) error {
		if u.Lines, err = store.UsageLines(tx); err != nil {
			return err
		}
		if u.Limits, err = store.LimitLines(tx); err != nil {
			return err
		}
		u.Budgets, err = store.BudgetLines(tx)
		return err
	})
	return
}

// defaultAttempts is how many agent runs real work may take before the user is asked (starting value).
const defaultAttempts = 60

// Allow lets a run that reached its limit go on.
func (s *Server) Allow(ctx context.Context, run int64, more int) error {
	if more <= 0 {
		return refuse("bad_request", "say how many more agent runs to allow")
	}
	return s.db.Write(ctx, "allow", func(tx *store.Tx) error {
		ok, err := store.AllowMore(tx, run, more)
		if err == nil && !ok {
			return refuse("not_found", "run %d has no such limit", run)
		}
		return err
	})
}
