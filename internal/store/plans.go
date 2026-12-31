package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type Option struct {
	ID       int64
	PlanID   int64
	Date     string
	Slot     int
	MealID   int64
	MealName string
	Score    float64
	Reason   string
	Chosen   bool
}

type Plan struct {
	ID           int64
	WeekStart    string
	ModelVersion int
	CreatedAt    string
	Options      []Option
}

var ErrNotFound = errors.New("not found")

func (s *Store) PlanForWeek(ctx context.Context, weekStart time.Time) (*Plan, error) {
	p := &Plan{}
	err := s.DB.QueryRowContext(ctx, `SELECT id, week_start::text, model_version, to_char(created_at, 'YYYY-MM-DD HH24:MI:SS') FROM plans WHERE week_start = $1`,
		FormatDate(weekStart)).Scan(&p.ID, &p.WeekStart, &p.ModelVersion, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT o.id, o.plan_id, o.date::text, o.slot, o.meal_id, m.name, o.score, o.reason, o.chosen
		FROM plan_options o JOIN meals m ON m.id = o.meal_id WHERE o.plan_id = $1 ORDER BY o.date, o.slot`, p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var o Option
		if err := rows.Scan(&o.ID, &o.PlanID, &o.Date, &o.Slot, &o.MealID, &o.MealName, &o.Score, &o.Reason, &o.Chosen); err != nil {
			return nil, err
		}
		p.Options = append(p.Options, o)
	}
	return p, rows.Err()
}

// SavePlanDays writes options for the given days, replacing whatever options
// those days had. Other days of the plan are left untouched.
func (s *Store) SavePlanDays(ctx context.Context, weekStart time.Time, modelVersion int, opts []Option) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		var planID int64
		err := tx.QueryRowContext(ctx, `INSERT INTO plans(week_start, model_version) VALUES($1, $2)
			ON CONFLICT (week_start) DO UPDATE SET model_version = excluded.model_version, created_at = now()
			RETURNING id`, FormatDate(weekStart), modelVersion).Scan(&planID)
		if err != nil {
			return err
		}
		cleared := map[string]bool{}
		for _, o := range opts {
			if !cleared[o.Date] {
				if _, err := tx.ExecContext(ctx, `DELETE FROM plan_options WHERE plan_id = $1 AND date = $2`, planID, o.Date); err != nil {
					return err
				}
				cleared[o.Date] = true
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO plan_options(plan_id, date, slot, meal_id, score, reason) VALUES($1,$2,$3,$4,$5,$6)`,
				planID, o.Date, o.Slot, o.MealID, o.Score, o.Reason); err != nil {
				return err
			}
		}
		return nil
	})
}

// recordDinner replaces whatever was logged as the home dinner for date.
func recordDinner(ctx context.Context, tx *sql.Tx, date string, mealID int64, source string) error {
	stmts := []struct {
		q    string
		args []any
	}{
		{`DELETE FROM history WHERE date = $1 AND source IN ('plan', 'manual')`, []any{date}},
		{`DELETE FROM skipped_days WHERE date = $1`, []any{date}},
		{`UPDATE plan_options SET chosen = false WHERE date = $1`, []any{date}},
		{`INSERT INTO history(meal_id, date, source) VALUES($1, $2, $3) ON CONFLICT (meal_id, date) DO NOTHING`, []any{mealID, date, source}},
	}
	for _, st := range stmts {
		if _, err := tx.ExecContext(ctx, st.q, st.args...); err != nil {
			return err
		}
	}
	return nil
}

// ChooseOption marks a plan option as what's for dinner that day.
func (s *Store) ChooseOption(ctx context.Context, optionID int64) (date string, err error) {
	err = s.Tx(ctx, func(tx *sql.Tx) error {
		var mealID int64
		if err := tx.QueryRowContext(ctx, `SELECT date::text, meal_id FROM plan_options WHERE id = $1`, optionID).Scan(&date, &mealID); err != nil {
			return err
		}
		if err := recordDinner(ctx, tx, date, mealID, "plan"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE plan_options SET chosen = true WHERE id = $1`, optionID)
		return err
	})
	return date, err
}

// RecordOther logs a dinner that wasn't one of the options, creating the meal if new.
func (s *Store) RecordOther(ctx context.Context, date, name string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		id, _, err := EnsureMeal(ctx, tx, name)
		if err != nil {
			return err
		}
		return recordDinner(ctx, tx, date, id, "manual")
	})
}

// SkipDay records that no home dinner was made (or will be) on date.
func (s *Store) SkipDay(ctx context.Context, date, reason string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM history WHERE date = $1 AND source IN ('plan', 'manual')`,
			`UPDATE plan_options SET chosen = false WHERE date = $1`,
		} {
			if _, err := tx.ExecContext(ctx, q, date); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO skipped_days(date, reason) VALUES($1, $2)
			ON CONFLICT (date) DO UPDATE SET reason = excluded.reason`, date, reason)
		return err
	})
}

// ClearDay undoes a pick, "other" or skip for date.
func (s *Store) ClearDay(ctx context.Context, date string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM history WHERE date = $1 AND source IN ('plan', 'manual')`,
			`DELETE FROM skipped_days WHERE date = $1`,
			`UPDATE plan_options SET chosen = false WHERE date = $1`,
		} {
			if _, err := tx.ExecContext(ctx, q, date); err != nil {
				return err
			}
		}
		return nil
	})
}

// DayStatus summarizes what happened on each date in [from, to].
type DayStatus struct {
	Dinner     *HistoryEntry // what was logged (plan pick or manual)
	Skipped    bool
	SkipReason string
	Feedback   *Feedback
}

func (s *Store) DayStatuses(ctx context.Context, from, to string) (map[string]*DayStatus, error) {
	out := map[string]*DayStatus{}
	get := func(d string) *DayStatus {
		if out[d] == nil {
			out[d] = &DayStatus{}
		}
		return out[d]
	}
	hist, err := s.History(ctx, from, to, 0)
	if err != nil {
		return nil, err
	}
	for i := range hist {
		h := hist[i]
		if h.Source == "plan" || h.Source == "manual" || get(h.Date).Dinner == nil {
			get(h.Date).Dinner = &h
		}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT date::text, reason FROM skipped_days WHERE date BETWEEN $1 AND $2`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d, r string
		if err := rows.Scan(&d, &r); err != nil {
			return nil, err
		}
		get(d).Skipped, get(d).SkipReason = true, r
	}
	fbs, err := s.FeedbackBetween(ctx, from, to)
	if err != nil {
		return nil, err
	}
	for i := range fbs {
		f := fbs[i]
		if ds := out[f.Date]; ds != nil && ds.Dinner != nil && ds.Dinner.MealID == f.MealID {
			ds.Feedback = &f
		}
	}
	return out, nil
}
