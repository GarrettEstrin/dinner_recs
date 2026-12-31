package model

import (
	"fmt"
	"sort"
	"time"

	"dinnerrecs/internal/store"
)

// Index precomputes per-meal history so features can be evaluated "as of"
// any date without leaking the future into training examples.
type Index struct {
	Meals     map[int64]store.Meal
	cooked    map[int64][]time.Time // sorted ascending
	ratings   map[int64][]rating    // sorted ascending by date
	firstSeen map[int64]time.Time
}

type rating struct {
	date      time.Time
	stars     int
	makeAgain *bool
}

func NewIndex(ds *store.Dataset) *Index {
	ix := &Index{
		Meals:     map[int64]store.Meal{},
		cooked:    map[int64][]time.Time{},
		ratings:   map[int64][]rating{},
		firstSeen: map[int64]time.Time{},
	}
	for _, m := range ds.Meals {
		ix.Meals[m.ID] = m
		if t, err := store.ParseDate(m.Created); err == nil {
			ix.firstSeen[m.ID] = t
		}
	}
	for _, h := range ds.History {
		t, err := store.ParseDate(h.Date)
		if err != nil {
			continue
		}
		ix.cooked[h.MealID] = append(ix.cooked[h.MealID], t)
		if fs, ok := ix.firstSeen[h.MealID]; !ok || t.Before(fs) {
			ix.firstSeen[h.MealID] = t
		}
	}
	for id := range ix.cooked {
		sort.Slice(ix.cooked[id], func(i, j int) bool { return ix.cooked[id][i].Before(ix.cooked[id][j]) })
	}
	for _, f := range ds.Feedback {
		t, err := store.ParseDate(f.Date)
		if err != nil {
			continue
		}
		ix.ratings[f.MealID] = append(ix.ratings[f.MealID], rating{t, f.Rating, f.MakeAgain})
	}
	for id := range ix.ratings {
		sort.Slice(ix.ratings[id], func(i, j int) bool { return ix.ratings[id][i].date.Before(ix.ratings[id][j].date) })
	}
	return ix
}

// KnownBy reports whether a meal existed in the repertoire on date d.
func (ix *Index) KnownBy(id int64, d time.Time) bool {
	fs, ok := ix.firstSeen[id]
	return !ok || !fs.After(d)
}

// LastCooked returns the most recent cook date strictly before d.
func (ix *Index) LastCooked(id int64, d time.Time) (time.Time, bool) {
	ts := ix.cooked[id]
	i := sort.Search(len(ts), func(i int) bool { return !ts[i].Before(d) })
	if i == 0 {
		return time.Time{}, false
	}
	return ts[i-1], true
}

// CountBetween counts cooks in [from, to).
func (ix *Index) CountBetween(id int64, from, to time.Time) int {
	ts := ix.cooked[id]
	lo := sort.Search(len(ts), func(i int) bool { return !ts[i].Before(from) })
	hi := sort.Search(len(ts), func(i int) bool { return !ts[i].Before(to) })
	return hi - lo
}

// AddCook records a hypothetical cook (used while planning a week so later
// days see earlier days' picks).
func (ix *Index) AddCook(id int64, d time.Time) {
	ts := append(ix.cooked[id], d)
	sort.Slice(ts, func(i, j int) bool { return ts[i].Before(ts[j]) })
	ix.cooked[id] = ts
}

// TypicalGap is the median number of days between cooks of a meal (0 if it
// has been cooked fewer than 4 times).
func (ix *Index) TypicalGap(id int64) int {
	ts := ix.cooked[id]
	if len(ts) < 4 {
		return 0
	}
	gaps := make([]int, 0, len(ts)-1)
	for i := 1; i < len(ts); i++ {
		gaps = append(gaps, daysBetween(ts[i-1], ts[i]))
	}
	sort.Ints(gaps)
	return gaps[len(gaps)/2]
}

func (ix *Index) ratingsBefore(id int64, d time.Time) []rating {
	rs := ix.ratings[id]
	i := sort.Search(len(rs), func(i int) bool { return !rs[i].date.Before(d) })
	return rs[:i]
}

func daysBetween(a, b time.Time) int { return int(b.Sub(a).Hours() / 24) }

func season(m time.Month) string {
	switch m {
	case time.December, time.January, time.February:
		return "winter"
	case time.March, time.April, time.May:
		return "spring"
	case time.June, time.July, time.August:
		return "summer"
	}
	return "fall"
}

func recencyBucket(days int, ok bool) string {
	switch {
	case !ok:
		return "never"
	case days < 7:
		return "lt1w"
	case days < 14:
		return "1-2w"
	case days < 30:
		return "2-4w"
	case days < 60:
		return "1-2m"
	case days < 120:
		return "2-4m"
	case days < 365:
		return "4-12m"
	}
	return "gt1y"
}

func freqBucket(n int) string {
	switch {
	case n == 0:
		return "0"
	case n <= 2:
		return "1-2"
	case n <= 5:
		return "3-5"
	case n <= 11:
		return "6-11"
	}
	return "12+"
}

// Features describes meal `id` as a candidate dinner on date d. Every feature
// is binary; the model learns one weight per feature string.
func (ix *Index) Features(id int64, d time.Time) []string {
	m := ix.Meals[id]
	dow := d.Weekday().String()[:3]
	sea := season(d.Month())
	f := make([]string, 0, 32)
	add := func(format string, a ...any) { f = append(f, fmt.Sprintf(format, a...)) }

	add("bias")
	add("meal:%d", id)
	add("dow:%s|meal:%d", dow, id)
	add("season:%s|meal:%d", sea, id)
	add("effort:%d", m.Effort)
	add("dow:%s|effort:%d", dow, m.Effort)
	if m.Cuisine != "" {
		add("cuisine:%s", m.Cuisine)
		add("dow:%s|cuisine:%s", dow, m.Cuisine)
		add("season:%s|cuisine:%s", sea, m.Cuisine)
	}
	if m.Protein != "" {
		add("protein:%s", m.Protein)
		add("dow:%s|protein:%s", dow, m.Protein)
	}
	for _, t := range m.Tags {
		add("tag:%s", t)
		add("season:%s|tag:%s", sea, t)
		add("dow:%s|tag:%s", dow, t)
	}

	last, ok := ix.LastCooked(id, d)
	rec := recencyBucket(daysBetween(last, d), ok)
	freq := freqBucket(ix.CountBetween(id, d.AddDate(-1, 0, 0), d))
	add("recency:%s", rec)
	add("freq:%s", freq)
	add("recency:%s|freq:%s", rec, freq) // favorites tolerate shorter gaps

	if rs := ix.ratingsBefore(id, d); len(rs) > 0 {
		sum := 0
		for _, r := range rs {
			sum += r.stars
		}
		add("rating:%.0f", float64(sum)/float64(len(rs))+0.0001) // rounded average, 1..5
		if again := rs[len(rs)-1].makeAgain; again != nil {
			add("makeagain:%t", *again)
		}
	} else {
		add("rating:none")
	}
	return f
}
