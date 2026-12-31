package importer

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"dinnerrecs/internal/normalize"
)

// The household's sheets are one workbook per year with one tab per week.
// Tabs are named "M-N": the week starting on the Nth Monday of month M. Each
// tab has a "Day | Meal | Notes" header and a row per weekday. The "Week"
// cell inside a tab is often stale (copied from the previous week), so the
// tab name is authoritative.

var weekTabName = regexp.MustCompile(`^\s*(\d{1,2})\s*-\s*(\d)\s*$`)

// Entry is one day cell read from a weekly tab.
type Entry struct {
	Tab   string
	Row   int
	Date  time.Time
	Raw   string // the Meal cell, as typed
	Notes string
}

// WeekTabIssue is a tab that was skipped or looked suspicious.
type WeekTabIssue struct {
	Tab    string
	Reason string
}

type convention int

const (
	nthMondayConv     convention = iota // "9-1" = first Monday in September
	containsFirstConv                   // "9-1" = the week containing September 1st
)

// weekStart returns the Monday that tab "m-n" refers to under a convention.
func weekStart(y int, m time.Month, n int, c convention) (time.Time, bool) {
	first := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	d := first
	if c == nthMondayConv {
		for d.Weekday() != time.Monday {
			d = d.AddDate(0, 0, 1)
		}
	} else {
		for d.Weekday() != time.Monday {
			d = d.AddDate(0, 0, -1)
		}
	}
	d = d.AddDate(0, 0, 7*(n-1))
	// The week must still overlap month m.
	return d, !d.After(time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC)) && !d.AddDate(0, 0, 6).Before(first)
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

type holiday struct {
	re   *regexp.Regexp
	date func(y int) time.Time
}

func ymd(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// nthWeekday: n-th (1-based; -1 = last) weekday wd of month m.
func nthWeekday(y int, m time.Month, wd time.Weekday, n int) time.Time {
	if n < 0 {
		d := ymd(y, m+1, 0)
		for d.Weekday() != wd {
			d = d.AddDate(0, 0, -1)
		}
		return d
	}
	d := ymd(y, m, 1)
	for d.Weekday() != wd {
		d = d.AddDate(0, 0, 1)
	}
	return d.AddDate(0, 0, 7*(n-1))
}

func easter(y int) time.Time { // anonymous Gregorian algorithm
	a, b, c := y%19, y/100, y%100
	d, e := b/4, b%4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i, k := c/4, c%4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	month := (h + l - 7*m + 114) / 31
	day := (h+l-7*m+114)%31 + 1
	return ymd(y, time.Month(month), day)
}

var holidays = []holiday{
	{regexp.MustCompile(`(?i)thanksgiving`), func(y int) time.Time { return nthWeekday(y, time.November, time.Thursday, 4) }},
	{regexp.MustCompile(`(?i)christmas eve`), func(y int) time.Time { return ymd(y, time.December, 24) }},
	{regexp.MustCompile(`(?i)^\s*christmas( day)?\s*$`), func(y int) time.Time { return ymd(y, time.December, 25) }},
	{regexp.MustCompile(`(?i)new years? eve|\bnye\b`), func(y int) time.Time { return ymd(y, time.December, 31) }},
	{regexp.MustCompile(`(?i)new years? day`), func(y int) time.Time { return ymd(y, time.January, 1) }},
	{regexp.MustCompile(`(?i)valentine`), func(y int) time.Time { return ymd(y, time.February, 14) }},
	{regexp.MustCompile(`(?i)super ?bowl`), func(y int) time.Time {
		if y <= 2021 {
			return nthWeekday(y, time.February, time.Sunday, 1)
		}
		return nthWeekday(y, time.February, time.Sunday, 2)
	}},
	{regexp.MustCompile(`(?i)easter`), easter},
	{regexp.MustCompile(`(?i)mother'?s day`), func(y int) time.Time { return nthWeekday(y, time.May, time.Sunday, 2) }},
	{regexp.MustCompile(`(?i)father'?s day`), func(y int) time.Time { return nthWeekday(y, time.June, time.Sunday, 3) }},
	{regexp.MustCompile(`(?i)4th of july|fourth of july|july 4`), func(y int) time.Time { return ymd(y, time.July, 4) }},
	{regexp.MustCompile(`(?i)halloween`), func(y int) time.Time { return ymd(y, time.October, 31) }},
	{regexp.MustCompile(`(?i)labor day`), func(y int) time.Time { return nthWeekday(y, time.September, time.Monday, 1) }},
	{regexp.MustCompile(`(?i)memorial day`), func(y int) time.Time { return nthWeekday(y, time.May, time.Monday, -1) }},
}

// anchorScore rates how well a candidate week start fits the holidays
// mentioned in a tab: +3 when a holiday lands on its exact day, +1 when it
// is a day off (a party the evening before, say).
func anchorScore(sh Sheet, start time.Time) int {
	score := 0
	for _, row := range sh.Rows {
		if len(row) == 0 {
			continue
		}
		wd, ok := dayLabel(row[0])
		if !ok {
			continue
		}
		date := start.AddDate(0, 0, (int(wd)+6)%7)
		for _, cell := range row { // includes labels like "Monday // Labor Day"
			for _, h := range holidays {
				if !h.re.MatchString(cell) {
					continue
				}
				diff := date.Sub(h.date(date.Year())).Hours() / 24
				switch {
				case diff == 0:
					score += 3
				case diff == 1 || diff == -1:
					score++
				}
			}
		}
	}
	return score
}

// IsWeekTabWorkbook reports whether most tabs look like "M-N" week tabs.
func IsWeekTabWorkbook(sheets []Sheet) bool {
	n := 0
	for _, s := range sheets {
		if weekTabName.MatchString(s.Name) {
			n++
		}
	}
	return n >= 1 && n*2 >= len(sheets)-3
}

// ReadWeekTabs extracts every filled-in day from a weekly-tab workbook whose
// weeks belong to year (January tabs listed above a December tab belong to
// year+1: the 2021 workbook ran into early 2022).
func ReadWeekTabs(sheets []Sheet, year int) ([]Entry, []WeekTabIssue) {
	var entries []Entry
	var issues []WeekTabIssue

	// January tabs above a December tab roll into the next year.
	decemberBelow := make([]bool, len(sheets))
	seenDec := false
	for i := len(sheets) - 1; i >= 0; i-- {
		decemberBelow[i] = seenDec
		if m := weekTabName.FindStringSubmatch(sheets[i].Name); m != nil && m[1] == "12" {
			seenDec = true
		}
	}

	type tab struct {
		idx        int
		month, nth int
		year       int
	}
	var tabs []tab
	for i, sh := range sheets {
		m := weekTabName.FindStringSubmatch(sh.Name)
		if m == nil {
			issues = append(issues, WeekTabIssue{sh.Name, "not a week tab (template / ideas) — skipped"})
			continue
		}
		month, _ := strconv.Atoi(m[1])
		nth, _ := strconv.Atoi(m[2])
		if month < 1 || month > 12 || nth < 1 {
			issues = append(issues, WeekTabIssue{sh.Name, "bad week tab name — skipped"})
			continue
		}
		y := year
		if month == 1 && decemberBelow[i] {
			y++
		}
		tabs = append(tabs, tab{i, month, nth, y})
	}

	// Group tabs by month and pick a numbering convention for each month.
	type group struct {
		year  int
		month int
		tabs  []tab
		conv  convention
		fixed bool // both conventions agree (the 1st is a Monday)
	}
	groups := map[[2]int]*group{}
	var order [][2]int
	for _, t := range tabs {
		k := [2]int{t.year, t.month}
		if groups[k] == nil {
			first := time.Date(t.year, time.Month(t.month), 1, 0, 0, 0, 0, time.UTC)
			groups[k] = &group{year: t.year, month: t.month, fixed: first.Weekday() == time.Monday}
			order = append(order, k)
		}
		groups[k].tabs = append(groups[k].tabs, t)
	}
	scoreOf := func(g *group, c convention) int {
		sc := 0
		for _, t := range g.tabs {
			start, ok := weekStart(g.year, time.Month(g.month), t.nth, c)
			if !ok {
				return -1000
			}
			sc += anchorScore(sheets[t.idx], start)
		}
		return sc
	}
	assigned := map[string]bool{}
	decide := func(g *group, c convention) {
		g.conv = c
		for _, t := range g.tabs {
			if d, ok := weekStart(g.year, time.Month(g.month), t.nth, c); ok {
				assigned[d.Format("2006-01-02")] = true
			}
		}
	}
	collisions := func(g *group, c convention) int {
		n := 0
		for _, t := range g.tabs {
			if d, ok := weekStart(g.year, time.Month(g.month), t.nth, c); ok && assigned[d.Format("2006-01-02")] {
				n++
			}
		}
		return n
	}
	// Most certain months first, so their dates constrain the rest.
	type cand struct {
		g      *group
		sa, sb int
	}
	var cands []cand
	for _, k := range order {
		g := groups[k]
		if g.fixed {
			decide(g, nthMondayConv)
			continue
		}
		cands = append(cands, cand{g, scoreOf(g, nthMondayConv), scoreOf(g, containsFirstConv)})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		return abs(cands[i].sa-cands[i].sb) > abs(cands[j].sa-cands[j].sb)
	})
	for _, c := range cands {
		switch {
		case c.sa > c.sb:
			decide(c.g, nthMondayConv)
		case c.sb > c.sa:
			decide(c.g, containsFirstConv)
		case collisions(c.g, containsFirstConv) < collisions(c.g, nthMondayConv):
			decide(c.g, containsFirstConv)
		default:
			decide(c.g, nthMondayConv)
		}
	}

	seenWeeks := map[string]string{}
	for _, t := range tabs {
		s := sheets[t.idx]
		g := groups[[2]int{t.year, t.month}]
		start, _ := weekStart(t.year, time.Month(t.month), t.nth, g.conv)
		key := start.Format("2006-01-02")
		if prev, dup := seenWeeks[key]; dup {
			issues = append(issues, WeekTabIssue{s.Name, fmt.Sprintf("same week as tab %q (%s) — skipped", prev, key)})
			continue
		}
		seenWeeks[key] = s.Name

		mealCol, notesCol, header := -1, -1, -1
		for r, row := range s.Rows {
			for c, cell := range row {
				switch strings.ToLower(strings.TrimSpace(cell)) {
				case "meal", "dinner":
					mealCol = c
				case "notes", "note":
					notesCol = c
				}
			}
			if mealCol >= 0 {
				header = r
				break
			}
		}
		if mealCol < 0 {
			mealCol, header = 1, 0 // older tabs: Day | Meal without a header
		}
		cell := func(row []string, c int) string {
			if c >= 0 && c < len(row) {
				return strings.TrimSpace(row[c])
			}
			return ""
		}
		seenDays := map[time.Weekday]bool{}
		for r := header + 1; r < len(s.Rows); r++ {
			row := s.Rows[r]
			wd, ok := dayLabel(cell(row, 0))
			if !ok || seenDays[wd] {
				continue
			}
			seenDays[wd] = true
			raw := cell(row, mealCol)
			if raw == "" {
				continue
			}
			entries = append(entries, Entry{
				Tab: strings.TrimSpace(s.Name), Row: r + 1,
				Date:  start.AddDate(0, 0, (int(wd)+6)%7),
				Raw:   raw,
				Notes: cell(row, notesCol),
			})
		}
	}
	return entries, issues
}

// dayLabel reads a row label like "Monday", "Thursday/ SWIM" or
// "Monday // Labor Day".
func dayLabel(s string) (time.Weekday, bool) {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "/ ("); i > 0 {
		s = s[:i]
	}
	return normalize.Weekday(s)
}
