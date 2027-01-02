package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"dinnerrecs/internal/normalize"
)

type Meal struct {
	ID      int64
	Name    string
	Key     string
	Cuisine string
	Protein string
	Effort  int
	Tags    []string
	Active  bool
	Created string
	NoSides bool // one-pot meal: never suggest sides
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

const mealCols = `id, name, key, cuisine, protein, effort, tags, active, created_at::text, no_sides`

func scanMeal(sc interface{ Scan(...any) error }) (Meal, error) {
	var m Meal
	var tags string
	err := sc.Scan(&m.ID, &m.Name, &m.Key, &m.Cuisine, &m.Protein, &m.Effort, &tags, &m.Active, &m.Created, &m.NoSides)
	if tags != "" {
		m.Tags = strings.Split(tags, ",")
	}
	return m, err
}

func (s *Store) Meals(ctx context.Context, activeOnly bool) ([]Meal, error) {
	q := `SELECT ` + mealCols + ` FROM meals`
	if activeOnly {
		q += ` WHERE active`
	}
	q += ` ORDER BY lower(name), id`
	rows, err := s.DB.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Meal
	for rows.Next() {
		m, err := scanMeal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) Meal(ctx context.Context, id int64) (Meal, error) {
	return scanMeal(s.DB.QueryRowContext(ctx, `SELECT `+mealCols+` FROM meals WHERE id = $1`, id))
}

// FindMeal resolves a free-text name to a meal via its key or a known alias.
func FindMeal(ctx context.Context, q querier, name string) (int64, bool, error) {
	key := normalize.Key(name)
	var id int64
	err := q.QueryRowContext(ctx, `SELECT id FROM meals WHERE key = $1
		UNION ALL SELECT meal_id FROM meal_aliases WHERE key = $1 LIMIT 1`, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// EnsureMeal finds a meal by name or creates it. created reports whether it is new.
func EnsureMeal(ctx context.Context, q querier, name string) (id int64, created bool, err error) {
	id, ok, err := FindMeal(ctx, q, name)
	if err != nil || ok {
		return id, false, err
	}
	key := normalize.Key(name)
	if key == "" {
		return 0, false, errors.New("empty meal name")
	}
	err = q.QueryRowContext(ctx, `INSERT INTO meals(name, key) VALUES($1, $2) RETURNING id`, normalize.Display(name), key).Scan(&id)
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

func (s *Store) EnsureMeal(ctx context.Context, name string) (int64, bool, error) {
	return EnsureMeal(ctx, s.DB, name)
}

// FillMealAttrs sets cuisine/protein/tags on a meal only where they are still blank.
func FillMealAttrs(ctx context.Context, q querier, id int64, cuisine, protein string, tags []string) error {
	_, err := q.ExecContext(ctx, `UPDATE meals SET
		cuisine = CASE WHEN cuisine = '' THEN $1 ELSE cuisine END,
		protein = CASE WHEN protein = '' THEN $2 ELSE protein END,
		tags    = CASE WHEN tags    = '' THEN $3 ELSE tags    END
		WHERE id = $4`, normalize.Label(cuisine), normalize.Label(protein), strings.Join(tags, ","), id)
	return err
}

// SetMealAttrs overwrites a meal's attributes (used when an import creates a
// meal it has curated attributes for).
func SetMealAttrs(ctx context.Context, q querier, id int64, cuisine, protein string, effort int, tags []string) error {
	_, err := q.ExecContext(ctx, `UPDATE meals SET cuisine=$1, protein=$2, effort=$3, tags=$4 WHERE id=$5`,
		normalize.Label(cuisine), normalize.Label(protein), effort, strings.Join(tags, ","), id)
	return err
}

func (s *Store) UpdateMeal(ctx context.Context, m Meal) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE meals SET name=$1, cuisine=$2, protein=$3, effort=$4, tags=$5, active=$6, no_sides=$7 WHERE id=$8`,
		strings.TrimSpace(m.Name), normalize.Label(m.Cuisine), normalize.Label(m.Protein), m.Effort,
		strings.Join(m.Tags, ","), m.Active, m.NoSides, m.ID)
	return err
}

// MergeMeals folds meal `from` into meal `into`: history, feedback and plan
// options move over, and from's key becomes an alias so future imports of
// that spelling resolve correctly.
func (s *Store) MergeMeals(ctx context.Context, from, into int64) error {
	if from == into {
		return errors.New("cannot merge a meal into itself")
	}
	return s.Tx(ctx, func(tx *sql.Tx) error {
		stmts := []string{
			`INSERT INTO meal_aliases(key, meal_id) SELECT key, $2 FROM meals WHERE id = $1 ON CONFLICT (key) DO NOTHING`,
			`UPDATE meal_aliases SET meal_id = $2 WHERE meal_id = $1`,
			// Where both meals were logged on the same day, keep the target's row.
			`DELETE FROM history h WHERE h.meal_id = $1 AND EXISTS (SELECT 1 FROM history t WHERE t.meal_id = $2 AND t.date = h.date)`,
			`UPDATE history SET meal_id = $2 WHERE meal_id = $1`,
			`DELETE FROM feedback f WHERE f.meal_id = $1 AND EXISTS (SELECT 1 FROM feedback t WHERE t.meal_id = $2 AND t.date = f.date)`,
			`UPDATE feedback SET meal_id = $2 WHERE meal_id = $1`,
			`UPDATE plan_options SET meal_id = $2 WHERE meal_id = $1`,
			`INSERT INTO meal_sides(meal_id, side_id) SELECT $2, side_id FROM meal_sides WHERE meal_id = $1 ON CONFLICT DO NOTHING`,
			`UPDATE meals t SET
				cuisine = CASE WHEN t.cuisine = '' THEN f.cuisine ELSE t.cuisine END,
				protein = CASE WHEN t.protein = '' THEN f.protein ELSE t.protein END,
				tags    = CASE WHEN t.tags    = '' THEN f.tags    ELSE t.tags    END
				FROM meals f WHERE f.id = $1 AND t.id = $2`,
			`DELETE FROM meals WHERE id = $1`,
		}
		for _, q := range stmts {
			args := []any{from, into}
			if !strings.Contains(q, "$2") { // Postgres rejects unused parameters
				args = args[:1]
			}
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return err
			}
		}
		return nil
	})
}

type MealStat struct {
	Meal
	Times     int
	LastDate  string
	AvgRating float64
	Ratings   int
}

func (s *Store) MealStats(ctx context.Context) ([]MealStat, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+prefixCols("m.")+`,
		(SELECT COUNT(*) FROM history h WHERE h.meal_id = m.id),
		COALESCE((SELECT MAX(date)::text FROM history h WHERE h.meal_id = m.id), ''),
		COALESCE((SELECT AVG(rating)::float8 FROM feedback f WHERE f.meal_id = m.id), 0),
		(SELECT COUNT(*) FROM feedback f WHERE f.meal_id = m.id)
		FROM meals m ORDER BY lower(m.name), m.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MealStat
	for rows.Next() {
		var st MealStat
		var tags string
		if err := rows.Scan(&st.ID, &st.Name, &st.Key, &st.Cuisine, &st.Protein, &st.Effort, &tags, &st.Active, &st.Created, &st.NoSides,
			&st.Times, &st.LastDate, &st.AvgRating, &st.Ratings); err != nil {
			return nil, err
		}
		if tags != "" {
			st.Tags = strings.Split(tags, ",")
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func prefixCols(p string) string {
	cols := strings.Split(mealCols, ", ")
	for i := range cols {
		cols[i] = p + cols[i]
	}
	return strings.Join(cols, ", ")
}
