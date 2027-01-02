package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"dinnerrecs/internal/normalize"
)

type Side struct {
	ID     int64
	Name   string
	Key    string
	Kind   string // starch | veg | salad | bread | other
	Active bool
}

// SideKinds are the allowed values of Side.Kind, in display order.
var SideKinds = []string{"starch", "veg", "salad", "bread", "other"}

const sideCols = `id, name, key, kind, active`

func scanSide(sc interface{ Scan(...any) error }) (Side, error) {
	var x Side
	err := sc.Scan(&x.ID, &x.Name, &x.Key, &x.Kind, &x.Active)
	return x, err
}

type rowsQuerier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func querySides(ctx context.Context, q rowsQuerier, query string, args ...any) ([]Side, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Side
	for rows.Next() {
		x, err := scanSide(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// FindSide resolves a name to a side via its key or a known alias.
func FindSide(ctx context.Context, q querier, name string) (int64, bool, error) {
	key := normalize.Key(name)
	var id int64
	err := q.QueryRowContext(ctx, `SELECT id FROM sides WHERE key = $1
		UNION ALL SELECT side_id FROM side_aliases WHERE key = $1 LIMIT 1`, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// EnsureSide finds a side by name or creates it with the given kind
// ("other" if blank or unknown).
func EnsureSide(ctx context.Context, q querier, name, kind string) (int64, bool, error) {
	id, ok, err := FindSide(ctx, q, name)
	if err != nil || ok {
		return id, false, err
	}
	key := normalize.Key(name)
	if key == "" {
		return 0, false, errors.New("empty side name")
	}
	if !validKind(kind) {
		kind = "other"
	}
	err = q.QueryRowContext(ctx, `INSERT INTO sides(name, key, kind) VALUES($1, $2, $3) RETURNING id`,
		normalize.Display(name), key, kind).Scan(&id)
	return id, err == nil, err
}

func validKind(k string) bool {
	for _, x := range SideKinds {
		if x == k {
			return true
		}
	}
	return false
}

func (s *Store) Sides(ctx context.Context, activeOnly bool) ([]Side, error) {
	q := `SELECT ` + sideCols + ` FROM sides`
	if activeOnly {
		q += ` WHERE active`
	}
	return querySides(ctx, s.DB, q+` ORDER BY lower(name), id`)
}

func (s *Store) Side(ctx context.Context, id int64) (Side, error) {
	return scanSide(s.DB.QueryRowContext(ctx, `SELECT `+sideCols+` FROM sides WHERE id = $1`, id))
}

func (s *Store) UpdateSide(ctx context.Context, x Side) error {
	if !validKind(x.Kind) {
		return errors.New("unknown side kind")
	}
	name := strings.TrimSpace(x.Name)
	if name == "" {
		return errors.New("empty side name")
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE sides SET name=$1, kind=$2, active=$3 WHERE id=$4`, name, x.Kind, x.Active, x.ID)
	return err
}

type SideStat struct {
	Side
	Times    int
	LastDate string
}

// SideStats lists every side with how often it was served.
func (s *Store) SideStats(ctx context.Context) ([]SideStat, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT s.id, s.name, s.key, s.kind, s.active,
		COUNT(h.id), COALESCE(MAX(h.date)::text, '')
		FROM sides s LEFT JOIN history_sides hs ON hs.side_id = s.id LEFT JOIN history h ON h.id = hs.history_id
		GROUP BY s.id ORDER BY lower(s.name), s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SideStat
	for rows.Next() {
		var st SideStat
		if err := rows.Scan(&st.ID, &st.Name, &st.Key, &st.Kind, &st.Active, &st.Times, &st.LastDate); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// MealSideCount is how often a side was served with one meal.
type MealSideCount struct {
	Side
	Times int
}

// MealSideCounts lists the sides served with a meal, most frequent first.
func (s *Store) MealSideCounts(ctx context.Context, mealID int64) ([]MealSideCount, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT s.id, s.name, s.key, s.kind, s.active, COUNT(*)
		FROM history h JOIN history_sides hs ON hs.history_id = h.id JOIN sides s ON s.id = hs.side_id
		WHERE h.meal_id = $1 GROUP BY s.id ORDER BY COUNT(*) DESC, lower(s.name)`, mealID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MealSideCount
	for rows.Next() {
		var c MealSideCount
		if err := rows.Scan(&c.ID, &c.Name, &c.Key, &c.Kind, &c.Active, &c.Times); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---- sides of logged dinners ----

// AddHistorySides links sides to a history row, ignoring ones already there.
// It returns how many links were new.
func AddHistorySides(ctx context.Context, q querier, historyID int64, sideIDs []int64) (int, error) {
	n := 0
	for _, id := range sideIDs {
		res, err := q.ExecContext(ctx, `INSERT INTO history_sides(history_id, side_id) VALUES($1, $2) ON CONFLICT DO NOTHING`, historyID, id)
		if err != nil {
			return n, err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			n++
		}
	}
	return n, nil
}

// dinnerRow is the history row shown as the day's dinner: a pick or manual
// entry if there is one, else an imported one.
func dinnerRow(ctx context.Context, q querier, date string) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, `SELECT id FROM history WHERE date = $1
		ORDER BY (source IN ('plan', 'manual')) DESC, id DESC LIMIT 1`, date).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

// SetDinnerSides replaces the sides of the dinner logged on date. Unknown
// names become new sides (kind "other", editable on the Sides page).
func (s *Store) SetDinnerSides(ctx context.Context, date string, names []string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		hid, err := dinnerRow(ctx, tx, date)
		if err != nil {
			return err
		}
		return setHistorySides(ctx, tx, hid, names)
	})
}

func setHistorySides(ctx context.Context, tx *sql.Tx, historyID int64, names []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM history_sides WHERE history_id = $1`, historyID); err != nil {
		return err
	}
	ids, err := ensureSides(ctx, tx, names)
	if err != nil {
		return err
	}
	_, err = AddHistorySides(ctx, tx, historyID, ids)
	return err
}

func ensureSides(ctx context.Context, q querier, names []string) ([]int64, error) {
	var ids []int64
	seen := map[int64]bool{}
	for _, n := range names {
		if strings.TrimSpace(n) == "" {
			continue
		}
		id, _, err := EnsureSide(ctx, q, n, "")
		if err != nil {
			return nil, err
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// historySides loads the sides of the given history rows.
func (s *Store) historySides(ctx context.Context, ids []int64) (map[int64][]Side, error) {
	out := map[int64][]Side{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT hs.history_id, `+prefixSideCols("s.")+`
		FROM history_sides hs JOIN sides s ON s.id = hs.side_id
		WHERE hs.history_id = ANY($1) ORDER BY hs.history_id, array_position(ARRAY['starch','veg','salad','bread','other'], s.kind), lower(s.name)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var hid int64
		var x Side
		if err := rows.Scan(&hid, &x.ID, &x.Name, &x.Key, &x.Kind, &x.Active); err != nil {
			return nil, err
		}
		out[hid] = append(out[hid], x)
	}
	return out, rows.Err()
}

func prefixSideCols(p string) string {
	cols := strings.Split(sideCols, ", ")
	for i := range cols {
		cols[i] = p + cols[i]
	}
	return strings.Join(cols, ", ")
}

// ---- usual sides ----

func (s *Store) UsualSides(ctx context.Context, mealID int64) ([]Side, error) {
	return querySides(ctx, s.DB, `SELECT `+prefixSideCols("s.")+` FROM meal_sides ms JOIN sides s ON s.id = ms.side_id
		WHERE ms.meal_id = $1 ORDER BY lower(s.name)`, mealID)
}

// SetUsualSides replaces a meal's usual sides.
func (s *Store) SetUsualSides(ctx context.Context, mealID int64, names []string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meal_sides WHERE meal_id = $1`, mealID); err != nil {
			return err
		}
		ids, err := ensureSides(ctx, tx, names)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT INTO meal_sides(meal_id, side_id) VALUES($1, $2)`, mealID, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- data for suggesting sides ----

// ServedSide is one side served with one dinner.
type ServedSide struct {
	MealID int64
	Date   string
	SideID int64
}

// SideData is everything the side suggester needs.
type SideData struct {
	Sides  []Side
	Served []ServedSide
	Usual  map[int64][]int64 // meal -> usual side ids
	// Cooks counts dinners per meal and how many of them had sides, so the
	// suggester knows which meals are usually served without any.
	Cooks     map[int64]int
	WithSides map[int64]int
	SideCount map[int64]int // total sides served, per meal
	NoSides   map[int64]bool
}

func (s *Store) LoadSideData(ctx context.Context) (*SideData, error) {
	d := &SideData{Usual: map[int64][]int64{}, Cooks: map[int64]int{}, WithSides: map[int64]int{}, SideCount: map[int64]int{}, NoSides: map[int64]bool{}}
	var err error
	if d.Sides, err = s.Sides(ctx, false); err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT h.meal_id, h.date::text, hs.side_id
		FROM history_sides hs JOIN history h ON h.id = hs.history_id ORDER BY h.date`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var x ServedSide
		if err := rows.Scan(&x.MealID, &x.Date, &x.SideID); err != nil {
			rows.Close()
			return nil, err
		}
		d.Served = append(d.Served, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.DB.QueryContext(ctx, `SELECT h.meal_id, COUNT(*),
		COUNT(*) FILTER (WHERE EXISTS (SELECT 1 FROM history_sides hs WHERE hs.history_id = h.id)),
		COALESCE(SUM((SELECT COUNT(*) FROM history_sides hs WHERE hs.history_id = h.id)), 0)
		FROM history h GROUP BY h.meal_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m int64
		var n, w, c int
		if err := rows.Scan(&m, &n, &w, &c); err != nil {
			rows.Close()
			return nil, err
		}
		d.Cooks[m], d.WithSides[m], d.SideCount[m] = n, w, c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.DB.QueryContext(ctx, `SELECT meal_id, side_id FROM meal_sides`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m, sd int64
		if err := rows.Scan(&m, &sd); err != nil {
			rows.Close()
			return nil, err
		}
		d.Usual[m] = append(d.Usual[m], sd)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.DB.QueryContext(ctx, `SELECT id FROM meals WHERE no_sides`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m int64
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		d.NoSides[m] = true
	}
	return d, rows.Err()
}
