package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type HistoryEntry struct {
	ID       int64
	MealID   int64
	MealName string
	Date     string
	Source   string
	Sides    []Side
}

// History lists cooked meals between from and to (inclusive, either may be
// empty), newest first. limit <= 0 means no limit.
func (s *Store) History(ctx context.Context, from, to string, limit int) ([]HistoryEntry, error) {
	q := `SELECT h.id, h.meal_id, m.name, h.date::text, h.source FROM history h JOIN meals m ON m.id = h.meal_id WHERE true`
	var args []any
	if from != "" {
		args = append(args, from)
		q += fmt.Sprintf(` AND h.date >= $%d`, len(args))
	}
	if to != "" {
		args = append(args, to)
		q += fmt.Sprintf(` AND h.date <= $%d`, len(args))
	}
	q += ` ORDER BY h.date DESC, h.id DESC`
	if limit > 0 {
		args = append(args, limit)
		q += fmt.Sprintf(` LIMIT $%d`, len(args))
	}
	return s.queryHistory(ctx, q, args...)
}

func (s *Store) queryHistory(ctx context.Context, q string, args ...any) ([]HistoryEntry, error) {
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []HistoryEntry
	var ids []int64
	for rows.Next() {
		var h HistoryEntry
		if err := rows.Scan(&h.ID, &h.MealID, &h.MealName, &h.Date, &h.Source); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, h)
		ids = append(ids, h.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sides, err := s.historySides(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Sides = sides[out[i].ID]
	}
	return out, nil
}

func (s *Store) MealHistory(ctx context.Context, mealID int64) ([]HistoryEntry, error) {
	return s.queryHistory(ctx, `SELECT h.id, h.meal_id, m.name, h.date::text, h.source FROM history h
		JOIN meals m ON m.id = h.meal_id WHERE h.meal_id = $1 ORDER BY h.date DESC`, mealID)
}

func (s *Store) DeleteHistory(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM history WHERE id = $1`, id)
	return err
}

// ---- feedback ----

type Feedback struct {
	ID        int64
	MealID    int64
	MealName  string
	Date      string
	Rating    int
	MakeAgain *bool
	Notes     string
}

func (s *Store) SaveFeedback(ctx context.Context, f Feedback) error {
	if f.Rating < 1 || f.Rating > 5 {
		return errors.New("rating must be 1-5")
	}
	var again sql.NullBool
	if f.MakeAgain != nil {
		again = sql.NullBool{Bool: *f.MakeAgain, Valid: true}
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO feedback(meal_id, date, rating, make_again, notes) VALUES($1,$2,$3,$4,$5)
		ON CONFLICT (meal_id, date) DO UPDATE SET rating=excluded.rating, make_again=excluded.make_again, notes=excluded.notes`,
		f.MealID, f.Date, f.Rating, again, f.Notes)
	return err
}

func (s *Store) FeedbackBetween(ctx context.Context, from, to string) ([]Feedback, error) {
	return s.queryFeedback(ctx, `WHERE f.date BETWEEN $1 AND $2 ORDER BY f.date`, from, to)
}

func (s *Store) MealFeedback(ctx context.Context, mealID int64) ([]Feedback, error) {
	return s.queryFeedback(ctx, `WHERE f.meal_id = $1 ORDER BY f.date DESC`, mealID)
}

func (s *Store) AllFeedback(ctx context.Context) ([]Feedback, error) {
	return s.queryFeedback(ctx, `ORDER BY f.date`)
}

func (s *Store) queryFeedback(ctx context.Context, where string, args ...any) ([]Feedback, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT f.id, f.meal_id, m.name, f.date::text, f.rating, f.make_again, f.notes
		FROM feedback f JOIN meals m ON m.id = f.meal_id `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Feedback
	for rows.Next() {
		var f Feedback
		var again sql.NullBool
		if err := rows.Scan(&f.ID, &f.MealID, &f.MealName, &f.Date, &f.Rating, &again, &f.Notes); err != nil {
			return nil, err
		}
		if again.Valid {
			b := again.Bool
			f.MakeAgain = &b
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ---- models ----

type ModelRecord struct {
	Version   int
	TrainedAt time.Time
	Metrics   json.RawMessage
	Weights   []byte
}

func (s *Store) SaveModel(ctx context.Context, trainedAt time.Time, metrics any, weights []byte) (int, error) {
	mj, err := json.Marshal(metrics)
	if err != nil {
		return 0, err
	}
	var v int
	err = s.Tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM models`).Scan(&v); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO models(version, trained_at, metrics, weights) VALUES($1, $2, $3, $4)`,
			v, trainedAt.UTC(), string(mj), weights)
		return err
	})
	return v, err
}

func (s *Store) LatestModel(ctx context.Context) (*ModelRecord, error) {
	var r ModelRecord
	var metrics string
	err := s.DB.QueryRowContext(ctx, `SELECT version, trained_at, metrics::text, weights FROM models ORDER BY version DESC LIMIT 1`).
		Scan(&r.Version, &r.TrainedAt, &metrics, &r.Weights)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.Metrics = json.RawMessage(metrics)
	return &r, nil
}

// ModelHistory lists models newest first, without weights.
func (s *Store) ModelHistory(ctx context.Context, limit int) ([]ModelRecord, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT version, trained_at, metrics::text FROM models ORDER BY version DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelRecord
	for rows.Next() {
		var r ModelRecord
		var metrics string
		if err := rows.Scan(&r.Version, &r.TrainedAt, &metrics); err != nil {
			return nil, err
		}
		r.Metrics = json.RawMessage(metrics)
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneModels keeps only the newest `keep` models.
func (s *Store) PruneModels(ctx context.Context, keep int) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM models WHERE version NOT IN (SELECT version FROM models ORDER BY version DESC LIMIT $1)`, keep)
	return err
}

// ---- training data ----

type PlanEvent struct {
	Date    string
	MealID  int64
	Chosen  bool
	DayDone bool // someone picked an option or logged another meal that day
}

// Dataset is everything the model needs, loaded in one go.
type Dataset struct {
	Meals    []Meal
	History  []HistoryEntry
	Feedback []Feedback
	Options  []PlanEvent
}

func (s *Store) LoadDataset(ctx context.Context) (*Dataset, error) {
	ds := &Dataset{}
	var err error
	if ds.Meals, err = s.Meals(ctx, false); err != nil {
		return nil, err
	}
	if ds.History, err = s.History(ctx, "", "", 0); err != nil {
		return nil, err
	}
	if ds.Feedback, err = s.AllFeedback(ctx); err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT o.date::text, o.meal_id, o.chosen,
		EXISTS(SELECT 1 FROM history h WHERE h.date = o.date AND h.source IN ('plan','manual'))
		FROM plan_options o WHERE o.date NOT IN (SELECT date FROM skipped_days)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e PlanEvent
		if err := rows.Scan(&e.Date, &e.MealID, &e.Chosen, &e.DayDone); err != nil {
			return nil, err
		}
		ds.Options = append(ds.Options, e)
	}
	return ds, rows.Err()
}
