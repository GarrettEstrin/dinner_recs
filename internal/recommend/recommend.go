// Package recommend turns model scores into a week of dinner options: three
// per day, distinct across the week, mixing safe bets with exploration.
package recommend

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"dinnerrecs/internal/model"
	"dinnerrecs/internal/store"
)

type Config struct {
	OptionsPerDay int
	MinGapDays    int     // don't suggest something cooked this recently
	Temperature   float64 // softmax temperature for sampling slot 2/3; higher = more variety
}

func DefaultConfig() Config {
	return Config{OptionsPerDay: 3, MinGapDays: 10, Temperature: 0.4}
}

// WeekStart returns the Monday on or before t (as a UTC date).
func WeekStart(t time.Time) time.Time {
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	off := (int(d.Weekday()) + 6) % 7
	return d.AddDate(0, 0, -off)
}

type scored struct {
	id     int64
	logit  float64
	feats  []string
	recent int // days since last cooked, -1 = never
}

// Planner generates options using one model and dataset snapshot.
type Planner struct {
	cfg   Config
	m     *model.Model
	ix    *model.Index
	meals []store.Meal // active meals
	rng   *rand.Rand
}

func NewPlanner(cfg Config, m *model.Model, ds *store.Dataset, seed uint64) *Planner {
	p := &Planner{cfg: cfg, m: m, ix: model.NewIndex(ds), rng: rand.New(rand.NewPCG(seed, seed+1))}
	for _, meal := range ds.Meals {
		if meal.Active {
			p.meals = append(p.meals, meal)
		}
	}
	return p
}

// Days builds options for each date. exclude holds meals that must not appear
// (e.g. already offered elsewhere in the week); it is updated as meals are
// used. With a small repertoire, a meal may repeat within the week, but never
// within two days of its last appearance.
func (p *Planner) Days(dates []time.Time, exclude map[int64]bool) []store.Option {
	var out []store.Option
	recent := map[int64]time.Time{} // meal -> last date it was offered in this run
	// Days with the strongest signal pick first, so a meal that clearly
	// belongs to one day (pizza on Friday) isn't used up earlier in the week.
	dates = append([]time.Time(nil), dates...)
	peak := map[time.Time]float64{}
	for _, d := range dates {
		peak[d] = math.Inf(-1)
		for _, meal := range p.meals {
			if !exclude[meal.ID] {
				peak[d] = math.Max(peak[d], p.m.Logit(p.ix.Features(meal.ID, d)))
			}
		}
	}
	sort.SliceStable(dates, func(i, j int) bool { return peak[dates[i]] > peak[dates[j]] })
	for _, d := range dates {
		opts := p.day(d, exclude)
		if len(opts) < p.cfg.OptionsPerDay {
			near := map[int64]bool{}
			for id, last := range recent {
				if gap := d.Sub(last); gap <= 48*time.Hour && gap >= -48*time.Hour {
					near[id] = true
				}
			}
			if relaxed := p.day(d, near); len(relaxed) > len(opts) {
				opts = relaxed
			}
		}
		for _, o := range opts {
			exclude[o.MealID] = true
			recent[o.MealID] = d
		}
		// Assume the best bet gets cooked so the rest of the week's recency
		// features account for it.
		if len(opts) > 0 {
			p.ix.AddCook(opts[0].MealID, d)
		}
		out = append(out, opts...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].Slot < out[j].Slot
	})
	return out
}

// AssumeCooked tells the planner a meal is (probably) being eaten on d, e.g.
// the best bet of an undecided day in the previous week's plan.
func (p *Planner) AssumeCooked(mealID int64, d time.Time) { p.ix.AddCook(mealID, d) }

func (p *Planner) day(d time.Time, exclude map[int64]bool) []store.Option {
	var cands []scored
	for _, meal := range p.meals {
		if exclude[meal.ID] {
			continue
		}
		recent := -1
		if last, ok := p.ix.LastCooked(meal.ID, d); ok {
			recent = int(d.Sub(last).Hours() / 24)
		}
		feats := p.ix.Features(meal.ID, d)
		cands = append(cands, scored{meal.ID, p.m.Logit(feats), feats, recent})
	}
	// Respect the minimum gap unless that would leave too few choices. A meal
	// that's habitually more frequent (weekly pizza) uses its own rhythm.
	var fresh []scored
	for _, c := range cands {
		gap := p.cfg.MinGapDays
		if tg := p.ix.TypicalGap(c.id); tg > 0 && tg < gap {
			gap = tg
		}
		if c.recent < 0 || c.recent >= gap {
			fresh = append(fresh, c)
		}
	}
	if len(fresh) >= p.cfg.OptionsPerDay {
		cands = fresh
	}
	if len(cands) == 0 {
		return nil
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].logit > cands[j].logit })

	var picked []scored
	reasons := []string{}
	for slot := 0; slot < p.cfg.OptionsPerDay && len(cands) > 0; slot++ {
		var i int
		var lead string
		switch slot {
		case 0: // best bet
			i = p.bestDiverse(cands, picked)
			lead = ""
		case p.cfg.OptionsPerDay - 1: // wildcard: favor meals not had in a long time
			i = p.sample(cands, picked, func(c scored) float64 {
				if c.recent < 0 || c.recent > 90 {
					return 1.0
				}
				return 0
			})
			lead = "Wildcard"
		default:
			i = p.sample(cands, picked, nil)
		}
		c := cands[i]
		cands = append(cands[:i], cands[i+1:]...)
		picked = append(picked, c)
		reasons = append(reasons, p.reason(c, lead))
	}

	out := make([]store.Option, len(picked))
	for i, c := range picked {
		out[i] = store.Option{Date: store.FormatDate(d), Slot: i + 1, MealID: c.id, Score: sigmoid(c.logit), Reason: reasons[i]}
	}
	return out
}

// similarity penalty: options on the same day should differ in cuisine/protein.
func (p *Planner) penalty(c scored, picked []scored) float64 {
	m := p.ix.Meals[c.id]
	pen := 0.0
	for _, o := range picked {
		om := p.ix.Meals[o.id]
		if m.Cuisine != "" && m.Cuisine == om.Cuisine {
			pen += 0.7
		}
		if m.Protein != "" && m.Protein == om.Protein {
			pen += 0.7
		}
	}
	return pen
}

func (p *Planner) bestDiverse(cands []scored, picked []scored) int {
	best, bestV := 0, math.Inf(-1)
	for i, c := range cands {
		if v := c.logit - p.penalty(c, picked); v > bestV {
			best, bestV = i, v
		}
	}
	return best
}

// sample draws from a softmax over (logit - penalty + bonus) / temperature.
func (p *Planner) sample(cands []scored, picked []scored, bonus func(scored) float64) int {
	vals := make([]float64, len(cands))
	maxV := math.Inf(-1)
	for i, c := range cands {
		v := c.logit - p.penalty(c, picked)
		if bonus != nil {
			v += bonus(c)
		}
		vals[i] = v / p.cfg.Temperature
		maxV = math.Max(maxV, vals[i])
	}
	total := 0.0
	for i := range vals {
		vals[i] = math.Exp(vals[i] - maxV)
		total += vals[i]
	}
	r := p.rng.Float64() * total
	for i, v := range vals {
		if r -= v; r <= 0 {
			return i
		}
	}
	return len(vals) - 1
}

func (p *Planner) reason(c scored, lead string) string {
	var parts []string
	if lead != "" {
		parts = append(parts, lead)
	}
	for _, ct := range p.m.Explain(c.feats, 4) {
		if s := model.Describe(ct.Feature); s != "" && !contains(parts, s) {
			parts = append(parts, s)
		}
		if len(parts) >= 2 {
			break
		}
	}
	switch {
	case c.recent < 0:
		parts = append(parts, "never logged before")
	case c.recent >= 30:
		parts = append(parts, fmt.Sprintf("last had %s ago", ago(c.recent)))
	}
	return strings.Join(parts, " · ")
}

func ago(days int) string {
	switch {
	case days >= 365:
		return fmt.Sprintf("%.1f years", float64(days)/365)
	case days >= 60:
		return fmt.Sprintf("%d months", days/30)
	}
	return fmt.Sprintf("%d weeks", days/7)
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func sigmoid(z float64) float64 { return 1 / (1 + math.Exp(-z)) }
