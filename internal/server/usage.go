package server

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// UsageLine adds up one duty's agent runs, within one run of a project.
type UsageLine struct {
	Project string  `json:"project"`
	Run     int64   `json:"run"`
	Duty    string  `json:"duty"`
	Model   string  `json:"model"`
	Times   int     `json:"times"`
	CostUSD float64 `json:"cost_usd"`
	Input   int64   `json:"input_tokens"`
	Cached  int64   `json:"cached_tokens"`
	Output  int64   `json:"output_tokens"`
}

// LimitLine is how much of a worker's plan is used.
type LimitLine struct {
	Worker string             `json:"worker"`
	Used   map[string]float64 `json:"used"`
	Paused string             `json:"paused,omitempty"`
	Until  *time.Time         `json:"paused_until,omitempty"`
}

// BudgetLine is what a project has spent of its budget, in dollars at API prices.
type BudgetLine struct {
	Project string  `json:"project"`
	Spent   float64 `json:"spent_usd"`
	Budget  float64 `json:"budget_usd"`
}

type Usage struct {
	Budgets []BudgetLine `json:"budgets"`
	Lines   []UsageLine  `json:"lines"`
	Limits  []LimitLine  `json:"limits"`
}

func (s *Server) Usage(ctx context.Context) (u Usage, err error) {
	err = s.db.Tx(ctx, "usage", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select j.name, r.id, a.duty, a.model, count(*), sum(a.cost_usd), sum(a.input_tokens)::bigint, sum(a.cached_tokens)::bigint, sum(a.output_tokens)::bigint
			from attempts a join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id join projects j on j.id = r.project_id
			group by j.name, r.id, a.duty, a.model order by r.id, min(a.id)`)
		if err != nil {
			return err
		}
		if u.Lines, err = pgx.CollectRows(rows, pgx.RowToStructByPos[UsageLine]); err != nil {
			return err
		}
		if rows, err = tx.Query(ctx, "select name, usage, paused, paused_until from workers where not revoked and usage <> '{}' order by id"); err != nil {
			return err
		}
		if u.Limits, err = pgx.CollectRows(rows, pgx.RowToStructByPos[LimitLine]); err != nil {
			return err
		}
		if rows, err = tx.Query(ctx, "select name, project_spent(id), budget_usd from projects where budget_usd is not null order by id"); err != nil {
			return err
		}
		u.Budgets, err = pgx.CollectRows(rows, pgx.RowToStructByPos[BudgetLine])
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
	return s.db.Tx(ctx, "allow", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `update runs set max_attempts = $2 + greatest(max_attempts, (select count(*) from attempts a join pieces g on g.id = a.piece_id
			where g.run_id = runs.id and g.kind <> 'plan')) where id = $1 and max_attempts is not null`, run, more)
		if err == nil && tag.RowsAffected() == 0 {
			return refuse("not_found", "run %d has no such limit", run)
		}
		return err
	})
}
