// Package importer loads historical dinners from the Google Sheets (as .xlsx
// downloads or CSV exports), cleaning and normalizing as it goes. Layouts:
//
//	weekly tabs: one tab per week named "M-N", rows Monday..Sunday (the household log; see weektabs.go)
//	long:        one row per dinner → Date | Meal | (Cuisine) | (Protein) | (Tags) | (Rating) | (Notes)
//	wide:        one row per week   → Week of | Mon | Tue | Wed | ...
//
// Every entry goes through the cleanup mapping (cleanup/meal_map.txt), which
// turns free text into canonical meals or "no home cooking" days.
//
// The header row and columns are detected from common names; anything
// ambiguous is reported rather than guessed.
package importer

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"dinnerrecs/internal/importer/cleanup"
	"dinnerrecs/internal/normalize"
	"dinnerrecs/internal/store"
)

type Options struct {
	DryRun      bool
	DefaultYear int // for dates like "3/14"; 0 = reject them
	Source      string
	// Extra values (lowercase) that mean "no home-cooked dinner".
	SkipWords []string
	// Cleaner maps raw entries to meals; nil uses the built-in mapping.
	Cleaner *cleanup.Cleaner
}

type Issue struct {
	Tab    string
	Row    int
	Value  string
	Reason string
}

type Report struct {
	Source       string
	Layout       string
	HeaderRow    int
	Columns      map[string]string // role -> header text
	Rows         int
	Dinners      int
	Duplicates   int
	SkippedDays  int
	SkipReasons  map[string]int // takeout / out / away / leftovers
	Blank        int
	Vague        int               // entries that don't say what was eaten
	Unmapped     map[string]int    // raw entries not in the mapping: imported as typed
	Fallbacks    map[string]string // raw -> meal, matched by main dish or typo tolerance
	NewMeals     []string
	MatchedMeals int
	Feedback     int
	Issues       []Issue
	Variants     map[string][]string // meal -> distinct raw entries merged into it
	Sides        int                 // side links added to dinners (new or already imported)
	UnknownSides map[string]int      // side text not in the side mapping: not imported
	DryRun       bool
}

var synonyms = map[string][]string{
	"date":    {"date", "day", "when", "date cooked", "cooked", "dinner date"},
	"meal":    {"meal", "dinner", "dish", "recipe", "what", "menu", "name", "entree", "food", "what's for dinner", "whats for dinner"},
	"cuisine": {"cuisine", "type", "style", "cuisine type"},
	"protein": {"protein", "main protein", "meat", "main"},
	"tags":    {"tags", "tag", "category", "categories", "labels", "label"},
	"rating":  {"rating", "stars", "score", "rate", "grade"},
	"notes":   {"notes", "note", "comments", "comment"},
	"week":    {"week", "week of", "week starting", "week start", "weekof", "date", "dates"},
}

var defaultSkips = []string{
	"out", "eat out", "ate out", "eating out", "dinner out", "restaurant", "takeout", "take out", "take-out",
	"delivery", "order in", "ordered in", "leftovers", "leftover", "fend for yourself", "ffy", "fyo", "cfy", "yoyo",
	"no dinner", "skip", "skipped", "travel", "traveling", "away", "vacation", "holiday", "party", "date night",
}

var blankWords = map[string]bool{"": true, "-": true, "--": true, "—": true, "n/a": true, "na": true, "none": true, "?": true, "tbd": true, "x": true}

func matchRole(h string, role string) bool {
	h = strings.ToLower(strings.TrimSpace(h))
	for _, s := range synonyms[role] {
		if h == s {
			return true
		}
	}
	return false
}

type layout struct {
	kind    string
	header  int
	cols    map[string]int
	dayCols map[int]time.Weekday
}

func detect(rows [][]string) (layout, error) {
	for r := 0; r < len(rows) && r < 15; r++ {
		row := rows[r]
		days := map[int]time.Weekday{}
		for i, h := range row {
			if d, ok := normalize.Weekday(h); ok {
				days[i] = d
			}
		}
		if len(days) >= 3 {
			l := layout{kind: "wide", header: r, cols: map[string]int{}, dayCols: days}
			for i, h := range row {
				if _, isDay := days[i]; !isDay && matchRole(h, "week") {
					l.cols["week"] = i
					break
				}
			}
			if _, ok := l.cols["week"]; !ok {
				return l, fmt.Errorf("row %d looks like a weekly grid (weekday columns) but no 'Week of' column was found", r+1)
			}
			return l, nil
		}
		cols := map[string]int{}
		for i, h := range row {
			for _, role := range []string{"date", "meal", "cuisine", "protein", "tags", "rating", "notes"} {
				if _, taken := cols[role]; !taken && matchRole(h, role) {
					cols[role] = i
					break
				}
			}
		}
		_, hasDate := cols["date"]
		_, hasMeal := cols["meal"]
		if hasDate && hasMeal {
			return layout{kind: "long", header: r, cols: cols}, nil
		}
	}
	return layout{}, errors.New("could not find a header row: expected columns like 'Date' and 'Meal', or 'Week of' plus weekday columns")
}

// cell is one dinner entry read from any layout, before cleanup.
type cell struct {
	row                     int
	tab                     string
	date                    time.Time
	raw                     string
	cuisine, protein, notes string
	tags                    []string
	rating                  int
}

// Import reads a CSV export and writes its dinners to the store.
func Import(ctx context.Context, s *store.Store, r io.Reader, opt Options) (*Report, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	rows, err := cr.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("read csv: %w", err)
	}
	rep := newReport(opt)
	cells, err := parseTable(rows, opt, rep)
	if err != nil {
		return nil, err
	}
	return rep, apply(ctx, s, cells, opt, rep)
}

// ImportFile imports a .csv or .xlsx file, picking the reader by extension.
func ImportFile(ctx context.Context, s *store.Store, name string, r io.Reader, opt Options) (*Report, error) {
	if opt.Source == "" {
		opt.Source = name
	}
	if strings.HasSuffix(strings.ToLower(name), ".xlsx") {
		return ImportXLSX(ctx, s, r, opt)
	}
	return Import(ctx, s, r, opt)
}

var yearInName = regexp.MustCompile(`(?:^|\D)(20\d\d)(?:\D|$)`)

// ImportXLSX reads a workbook downloaded from Google Sheets. A workbook of
// weekly "M-N" tabs is read as the household's dinner log, with the year taken
// from the file name ("Dinner 2023.xlsx") or opt.DefaultYear. Otherwise each
// tab is read like a CSV.
func ImportXLSX(ctx context.Context, s *store.Store, r io.Reader, opt Options) (*Report, error) {
	sheets, err := ReadWorkbook(r)
	if err != nil {
		return nil, err
	}
	rep := newReport(opt)
	var cells []cell
	if IsWeekTabWorkbook(sheets) {
		year := opt.DefaultYear
		if m := yearInName.FindStringSubmatch(opt.Source); m != nil {
			year, _ = strconv.Atoi(m[1])
		}
		if year == 0 {
			return nil, errors.New("weekly-tab workbook: put the year in the file name or pass a year")
		}
		rep.Layout = fmt.Sprintf("weekly tabs (%d)", year)
		entries, tabIssues := ReadWeekTabs(sheets, year)
		for _, ti := range tabIssues {
			rep.Issues = append(rep.Issues, Issue{Tab: ti.Tab, Reason: ti.Reason})
		}
		for _, e := range entries {
			rep.Rows++
			cells = append(cells, cell{row: e.Row, tab: e.Tab, date: e.Date, raw: e.Raw, notes: e.Notes})
		}
	} else {
		for _, sh := range sheets {
			cs, err := parseTable(sh.Rows, opt, rep)
			if err != nil {
				rep.Issues = append(rep.Issues, Issue{Tab: sh.Name, Reason: err.Error()})
				continue
			}
			for i := range cs {
				cs[i].tab = sh.Name
			}
			cells = append(cells, cs...)
		}
	}
	return rep, apply(ctx, s, cells, opt, rep)
}

func newReport(opt Options) *Report {
	return &Report{Source: opt.Source, Columns: map[string]string{}, Variants: map[string][]string{},
		Unmapped: map[string]int{}, SkipReasons: map[string]int{}, Fallbacks: map[string]string{}, UnknownSides: map[string]int{},
		DryRun: opt.DryRun}
}

// parseTable reads the "long" (one row per dinner) or "wide" (one row per
// week) layouts.
func parseTable(rows [][]string, opt Options, rep *Report) ([]cell, error) {
	l, err := detect(rows)
	if err != nil {
		return nil, err
	}
	rep.Layout, rep.HeaderRow = l.kind, l.header+1
	for role, i := range l.cols {
		rep.Columns[role] = rows[l.header][i]
	}
	for i, d := range l.dayCols {
		rep.Columns[d.String()] = rows[l.header][i]
	}
	get := func(row []string, i int) string {
		if i < len(row) {
			return strings.TrimSpace(row[i])
		}
		return ""
	}
	var cells []cell
	for r := l.header + 1; r < len(rows); r++ {
		row, rowNum := rows[r], r+1
		if allBlank(row) {
			continue
		}
		rep.Rows++
		switch l.kind {
		case "long":
			raw := get(row, l.cols["date"])
			date, ok := normalize.Date(raw, opt.DefaultYear)
			if !ok {
				rep.Issues = append(rep.Issues, Issue{Row: rowNum, Value: raw, Reason: "unparseable date"})
				continue
			}
			c := cell{row: rowNum, date: date, raw: get(row, l.cols["meal"])}
			if i, ok := l.cols["cuisine"]; ok {
				c.cuisine = get(row, i)
			}
			if i, ok := l.cols["protein"]; ok {
				c.protein = get(row, i)
			}
			if i, ok := l.cols["tags"]; ok {
				c.tags = normalize.Tags(get(row, i))
			}
			if i, ok := l.cols["notes"]; ok {
				c.notes = get(row, i)
			}
			if i, ok := l.cols["rating"]; ok {
				if v := get(row, i); v != "" {
					if n, ok := parseRating(v); ok {
						c.rating = n
					} else {
						rep.Issues = append(rep.Issues, Issue{Row: rowNum, Value: v, Reason: "unparseable rating (kept the dinner, dropped the rating)"})
					}
				}
			}
			cells = append(cells, c)
		case "wide":
			raw := get(row, l.cols["week"])
			week, ok := normalize.Date(raw, opt.DefaultYear)
			if !ok {
				rep.Issues = append(rep.Issues, Issue{Row: rowNum, Value: raw, Reason: "unparseable week date"})
				continue
			}
			for i, wd := range l.dayCols {
				date := week.AddDate(0, 0, (int(wd)-int(week.Weekday())+7)%7)
				cells = append(cells, cell{row: rowNum, date: date, raw: get(row, i)})
			}
		}
	}
	return cells, nil
}

type dinner struct {
	cell
	meal  string
	attrs *cleanup.Attrs
	sides []string
}

// apply cleans every cell and writes the result in one transaction.
func apply(ctx context.Context, s *store.Store, cells []cell, opt Options, rep *Report) error {
	cl := opt.Cleaner
	if cl == nil {
		cl = cleanup.Default()
	}
	skips := map[string]bool{}
	for _, w := range append(defaultSkips, opt.SkipWords...) {
		skips[strings.ToLower(w)] = true
	}

	var dinners []dinner
	type skipDay struct {
		date   time.Time
		reason string
	}
	var skipDays []skipDay
	variants := map[string]map[string]bool{}
	unmappedSpellings := map[string]map[string]int{} // key -> display -> count
	for _, c := range cells {
		low := strings.ToLower(strings.TrimSpace(c.raw))
		if blankWords[low] {
			rep.Blank++
			continue
		}
		res := cl.Resolve(c.raw)
		if res.Kind == cleanup.Unmapped && skips[low] {
			res = cleanup.Result{Kind: cleanup.Skip, Reason: "skip-word"}
		}
		switch res.Kind {
		case cleanup.Vague:
			rep.Vague++
		case cleanup.Skip:
			rep.SkipReasons[res.Reason]++
			skipDays = append(skipDays, skipDay{c.date, res.Reason})
		case cleanup.Meal:
			sides, unknown := cl.Sides(res.Meal, res.Rest)
			for _, u := range unknown {
				rep.UnknownSides[strings.ToLower(u)]++
			}
			d := dinner{cell: c, meal: res.Meal, sides: sides}
			if a, ok := cl.Meals[res.Meal]; ok {
				d.attrs = &a
			}
			dinners = append(dinners, d)
			if variants[res.Meal] == nil {
				variants[res.Meal] = map[string]bool{}
			}
			variants[res.Meal][strings.TrimSpace(c.raw)] = true
			if res.How == "prefix" || res.How == "fuzzy" {
				rep.Fallbacks[strings.TrimSpace(c.raw)] = res.Meal
			}
		case cleanup.Unmapped:
			k := normalize.Key(c.raw)
			if unmappedSpellings[k] == nil {
				unmappedSpellings[k] = map[string]int{}
			}
			unmappedSpellings[k][res.Meal]++
			rep.Unmapped[strings.TrimSpace(c.raw)]++
			dinners = append(dinners, dinner{cell: c, meal: res.Meal})
		}
	}
	// Unrecognized meals: the most common spelling wins.
	for i, d := range dinners {
		if sp := unmappedSpellings[normalize.Key(d.raw)]; sp != nil && d.attrs == nil {
			dinners[i].meal = bestSpelling(sp)
		}
	}
	sort.SliceStable(dinners, func(i, j int) bool { return dinners[i].date.Before(dinners[j].date) })

	err := s.Tx(ctx, func(tx *sql.Tx) error {
		seenNew := map[string]bool{}
		for _, d := range dinners {
			id, created, err := store.EnsureMeal(ctx, tx, d.meal)
			if err != nil {
				return fmt.Errorf("row %d: %w", d.row, err)
			}
			switch {
			case created:
				seenNew[d.meal] = true
				rep.NewMeals = append(rep.NewMeals, d.meal)
				if d.attrs != nil {
					if err := store.SetMealAttrs(ctx, tx, id, d.attrs.Cuisine, d.attrs.Protein, d.attrs.Effort, d.attrs.Tags); err != nil {
						return err
					}
				}
			case !seenNew[d.meal]:
				rep.MatchedMeals++
			}
			if d.cuisine != "" || d.protein != "" || len(d.tags) > 0 {
				if err := store.FillMealAttrs(ctx, tx, id, d.cuisine, d.protein, d.tags); err != nil {
					return err
				}
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO history(meal_id, date, source) VALUES($1, $2, 'import') ON CONFLICT (meal_id, date) DO NOTHING`, id, store.FormatDate(d.date))
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				rep.Duplicates++
			} else {
				rep.Dinners++
			}
			if len(d.sides) > 0 {
				// Also back-fills sides onto dinners imported before sides existed.
				var hid int64
				if err := tx.QueryRowContext(ctx, `SELECT id FROM history WHERE meal_id = $1 AND date = $2`, id, store.FormatDate(d.date)).Scan(&hid); err != nil {
					return err
				}
				var sideIDs []int64
				for _, name := range d.sides {
					sid, _, err := store.EnsureSide(ctx, tx, name, cl.SideKinds[name])
					if err != nil {
						return err
					}
					sideIDs = append(sideIDs, sid)
				}
				n, err := store.AddHistorySides(ctx, tx, hid, sideIDs)
				if err != nil {
					return err
				}
				rep.Sides += n
			}
			if d.rating > 0 {
				if _, err := tx.ExecContext(ctx, `INSERT INTO feedback(meal_id, date, rating, notes) VALUES($1,$2,$3,$4)
					ON CONFLICT (meal_id, date) DO NOTHING`, id, store.FormatDate(d.date), d.rating, d.notes); err != nil {
					return err
				}
				rep.Feedback++
			}
		}
		for _, sd := range skipDays {
			res, err := tx.ExecContext(ctx, `INSERT INTO skipped_days(date, reason) VALUES($1, $2) ON CONFLICT (date) DO NOTHING`, store.FormatDate(sd.date), sd.reason)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				rep.SkippedDays++
			}
		}
		if opt.DryRun {
			return errDryRun
		}
		return nil
	})
	if err != nil && !errors.Is(err, errDryRun) {
		return err
	}
	for meal, vs := range variants {
		if len(vs) > 1 {
			var names []string
			for n := range vs {
				names = append(names, n)
			}
			sort.Strings(names)
			rep.Variants[meal] = names
		}
	}
	for k, sp := range unmappedSpellings {
		if len(sp) > 1 {
			var names []string
			for n := range sp {
				names = append(names, n)
			}
			sort.Strings(names)
			rep.Variants[bestSpelling(sp)] = names
		}
		_ = k
	}
	return nil
}

var errDryRun = errors.New("dry run")

func bestSpelling(sp map[string]int) string {
	best, bestN := "", -1
	for name, n := range sp {
		if n > bestN || (n == bestN && name < best) {
			best, bestN = name, n
		}
	}
	return best
}

func parseRating(v string) (int, bool) {
	v = strings.TrimSpace(v)
	if n := strings.Count(v, "★") + strings.Count(v, "⭐") + strings.Count(v, "*"); n > 0 && n <= 5 {
		return n, true
	}
	v = strings.TrimSuffix(strings.TrimSuffix(v, "/5"), "/10")
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 {
		return 0, false
	}
	if f > 5 && f <= 10 { // 10-point scale
		f /= 2
	}
	if f > 5 {
		return 0, false
	}
	return max(1, int(f+0.5)), true
}

func allBlank(row []string) bool {
	for _, c := range row {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

// Duplicate is a pair of meals whose names are similar enough that they are
// probably the same dish.
type Duplicate struct {
	A, B  store.MealStat
	Score float64
}

// SuggestDuplicates finds likely duplicate meals for a human to confirm.
func SuggestDuplicates(meals []store.MealStat, threshold float64) []Duplicate {
	var out []Duplicate
	for i := 0; i < len(meals); i++ {
		for j := i + 1; j < len(meals); j++ {
			if sc := normalize.Similarity(meals[i].Key, meals[j].Key); sc >= threshold {
				a, b := meals[i], meals[j]
				if b.Times > a.Times { // keep the more common one as A (merge target)
					a, b = b, a
				}
				out = append(out, Duplicate{a, b, sc})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out
}

// Print writes a human-readable report.
func (r *Report) Print(w io.Writer) {
	mode := ""
	if r.DryRun {
		mode = " (DRY RUN — nothing saved)"
	}
	fmt.Fprintf(w, "Import %s%s\n", r.Source, mode)
	if r.HeaderRow > 0 {
		fmt.Fprintf(w, "  layout: %s, header on row %d\n", r.Layout, r.HeaderRow)
	} else {
		fmt.Fprintf(w, "  layout: %s\n", r.Layout)
	}
	for _, k := range sortedKeys(r.Columns) {
		fmt.Fprintf(w, "    %-9s ← %q\n", k, r.Columns[k])
	}
	fmt.Fprintf(w, "  entries: %d   dinners imported: %d   already present: %d   blank: %d   vague (ignored): %d\n",
		r.Rows, r.Dinners, r.Duplicates, r.Blank, r.Vague)
	var reasons []string
	for _, k := range sortedKeys(r.SkipReasons) {
		reasons = append(reasons, fmt.Sprintf("%s %d", k, r.SkipReasons[k]))
	}
	fmt.Fprintf(w, "  no-cook entries: %s (%d new days)\n", strings.Join(reasons, ", "), r.SkippedDays)
	fmt.Fprintf(w, "  meals: %d new, %d existing   ratings: %d\n", len(r.NewMeals), r.MatchedMeals, r.Feedback)
	if len(r.Unmapped) > 0 {
		fmt.Fprintf(w, "  NOT IN MAPPING — imported as typed (add to cleanup/meal_map.txt to fix):\n")
		for _, k := range sortedKeys(r.Unmapped) {
			fmt.Fprintf(w, "    %3d× %q\n", r.Unmapped[k], k)
		}
	}
	if r.Sides > 0 {
		fmt.Fprintf(w, "  sides: %d added to dinners\n", r.Sides)
	}
	if len(r.UnknownSides) > 0 {
		fmt.Fprintf(w, "  SIDES NOT IN MAPPING — skipped (add to cleanup/data/side_map.txt to fix):\n")
		for _, k := range sortedKeys(r.UnknownSides) {
			fmt.Fprintf(w, "    %3d× %q\n", r.UnknownSides[k], k)
		}
	}
	if len(r.Fallbacks) > 0 {
		fmt.Fprintf(w, "  matched by main dish / typo tolerance (%d) — check these:\n", len(r.Fallbacks))
		for _, k := range sortedKeys(r.Fallbacks) {
			fmt.Fprintf(w, "    %q → %s\n", k, r.Fallbacks[k])
		}
	}
	if len(r.Variants) > 0 {
		fmt.Fprintf(w, "  merged spellings:\n")
		for _, name := range sortedKeys(r.Variants) {
			fmt.Fprintf(w, "    %s ← %d variants\n", name, len(r.Variants[name]))
		}
	}
	if len(r.Issues) > 0 {
		fmt.Fprintf(w, "  issues (%d):\n", len(r.Issues))
		for _, is := range r.Issues {
			switch {
			case is.Tab != "":
				fmt.Fprintf(w, "    tab %q: %s\n", is.Tab, is.Reason)
			default:
				fmt.Fprintf(w, "    row %d: %s: %q\n", is.Row, is.Reason, is.Value)
			}
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
