// Package model is a logistic-regression ranker over sparse binary features:
// given a meal and a date, it estimates how likely that meal is to be a
// dinner the household picks and enjoys.
package model

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"dinnerrecs/internal/store"
)

type Model struct {
	Weights map[string]float64 `json:"weights"`
}

func (m *Model) Logit(feats []string) float64 {
	if m == nil {
		return 0
	}
	z := 0.0
	for _, f := range feats {
		z += m.Weights[f]
	}
	return z
}

func (m *Model) Score(feats []string) float64 { return sigmoid(m.Logit(feats)) }

func sigmoid(z float64) float64 { return 1 / (1 + math.Exp(-z)) }

func (m *Model) Marshal() ([]byte, error) { return json.Marshal(m) }

func Unmarshal(b []byte) (*Model, error) {
	var m Model
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m.Weights == nil {
		m.Weights = map[string]float64{}
	}
	return &m, nil
}

// Contribution is one feature's share of a score.
type Contribution struct {
	Feature string
	Weight  float64
}

// Explain returns the features pushing a score up the most, strongest first.
func (m *Model) Explain(feats []string, n int) []Contribution {
	var cs []Contribution
	for _, f := range feats {
		if f == "bias" || m == nil {
			continue
		}
		if w := m.Weights[f]; w > 0.05 {
			cs = append(cs, Contribution{f, w})
		}
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].Weight > cs[j].Weight })
	if len(cs) > n {
		cs = cs[:n]
	}
	return cs
}

// Describe turns a feature name into a short human reason.
func Describe(feature string) string {
	parts := strings.Split(feature, "|")
	kv := func(p string) (string, string) {
		k, v, _ := strings.Cut(p, ":")
		return k, v
	}
	if len(parts) == 2 {
		k1, v1 := kv(parts[0])
		k2, v2 := kv(parts[1])
		switch {
		case k1 == "dow" && k2 == "meal":
			return "A " + longDay(v1) + " regular"
		case k1 == "season" && k2 == "meal":
			return "A " + v1 + " favorite"
		case k1 == "dow" && k2 == "effort" && v2 == "1":
			return "Quick for a " + longDay(v1)
		case k1 == "dow" && k2 == "effort" && v2 == "3":
			return "You have time for it on " + longDay(v1) + "s"
		case k1 == "dow" && k2 == "effort":
			return ""
		case k1 == "dow":
			return "Fits your " + longDay(v1) + "s (" + pretty(v2) + ")"
		case k1 == "season":
			return "In season: " + pretty(v2)
		case k1 == "recency":
			return "Due for a repeat"
		}
		return ""
	}
	k, v := kv(feature)
	switch k {
	case "meal":
		return "A household favorite"
	case "cuisine":
		return "You like " + pretty(v) + " food"
	case "protein":
		return "You like " + pretty(v) + " dinners"
	case "tag":
		return "You like " + pretty(v) + " meals"
	case "rating":
		return "You rated it " + v + "★"
	case "makeagain":
		return "You said you'd make it again"
	case "recency":
		if v == "never" {
			return "Something new"
		}
		return "Been a while"
	case "freq":
		return "In regular rotation"
	case "effort":
		return map[string]string{"1": "Quick and easy", "2": "", "3": "Worth the effort"}[v]
	}
	return ""
}

func pretty(s string) string { return strings.ReplaceAll(s, "-", " ") }

func longDay(abbr string) string {
	for d := time.Sunday; d <= time.Saturday; d++ {
		if d.String()[:3] == abbr {
			return d.String()
		}
	}
	return abbr
}

// ---- training ----

type Config struct {
	Epochs       int
	LearningRate float64
	L2           float64
	NegPerPos    int
	HalfLifeDays float64 // older examples count less; tastes drift
	HoldoutPct   int     // share (%) of the most recent dinners held out to measure quality
	HoldoutMin   int     // ...but at least this many
	Seed         uint64
}

func DefaultConfig() Config {
	return Config{Epochs: 12, LearningRate: 0.1, L2: 3e-3, NegPerPos: 20, HalfLifeDays: 540, HoldoutPct: 10, HoldoutMin: 30, Seed: 42}
}

type sample struct {
	date  time.Time
	feats []string
	y, w  float64
}

// Metrics describe a training run. Ranking metrics come from replaying the
// held-out recent weeks: for each real dinner, where did the model rank it
// among every meal in the repertoire at the time?
type Metrics struct {
	Samples       int     `json:"samples"`
	Positives     int     `json:"positives"`
	Features      int     `json:"features"`
	Meals         int     `json:"meals"`
	TrainLogLoss  float64 `json:"train_log_loss"`
	HoldoutEvents int     `json:"holdout_events"`
	HitAt3        float64 `json:"hit_at_3"`
	HitAt10       float64 `json:"hit_at_10"`
	MRR           float64 `json:"mrr"`
	BaselineHit10 float64 `json:"baseline_hit_at_10"` // "most cooked in last year" ranking, for comparison
	DurationMS    int64   `json:"duration_ms"`
}

func (m Metrics) String() string {
	return fmt.Sprintf("samples=%d features=%d logloss=%.3f holdout=%d hit@3=%.2f hit@10=%.2f (baseline %.2f) mrr=%.3f",
		m.Samples, m.Features, m.TrainLogLoss, m.HoldoutEvents, m.HitAt3, m.HitAt10, m.BaselineHit10, m.MRR)
}

func buildSamples(ds *store.Dataset, ix *Index, cfg Config, rng *rand.Rand, now time.Time) []sample {
	var out []sample
	decay := func(d time.Time) float64 {
		return math.Pow(0.5, now.Sub(d).Hours()/24/cfg.HalfLifeDays)
	}
	ids := make([]int64, 0, len(ix.Meals))
	for id := range ix.Meals {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	cookedOn := map[string]map[int64]bool{}
	for _, h := range ds.History {
		if cookedOn[h.Date] == nil {
			cookedOn[h.Date] = map[int64]bool{}
		}
		cookedOn[h.Date][h.MealID] = true
	}

	// Positives: everything actually cooked, each paired with random meals
	// that were in the repertoire but not chosen that day.
	for _, h := range ds.History {
		d, err := store.ParseDate(h.Date)
		if err != nil {
			continue
		}
		w := decay(d)
		out = append(out, sample{d, ix.Features(h.MealID, d), 1, w})
		for k, tries := 0, 0; k < cfg.NegPerPos && tries < cfg.NegPerPos*10; tries++ {
			id := ids[rng.IntN(len(ids))]
			if cookedOn[h.Date][id] || !ix.KnownBy(id, d) {
				continue
			}
			out = append(out, sample{d, ix.Features(id, d), 0, w})
			k++
		}
	}
	// Options shown but passed over on a day something else was cooked are
	// explicit (if mild) rejections.
	for _, o := range ds.Options {
		if o.Chosen || !o.DayDone {
			continue
		}
		d, err := store.ParseDate(o.Date)
		if err != nil {
			continue
		}
		out = append(out, sample{d, ix.Features(o.MealID, d), 0, 1.5 * decay(d)})
	}
	// Ratings: bad meals and "never again" become strong negatives; great
	// meals get an extra positive.
	for _, f := range ds.Feedback {
		d, err := store.ParseDate(f.Date)
		if err != nil {
			continue
		}
		feats := ix.Features(f.MealID, d)
		switch {
		case f.MakeAgain != nil && !*f.MakeAgain:
			out = append(out, sample{d, feats, 0, 4 * decay(d)})
		case f.Rating <= 2:
			out = append(out, sample{d, feats, 0, float64(3-f.Rating) * 2 * decay(d)})
		case f.Rating == 5:
			out = append(out, sample{d, feats, 1, decay(d)})
		}
	}
	return out
}

func fit(samples []sample, cfg Config, rng *rand.Rand) (*Model, float64) {
	w := map[string]float64{}
	g2 := map[string]float64{}
	order := make([]int, len(samples))
	for i := range order {
		order[i] = i
	}
	var loss float64
	for epoch := 0; epoch < cfg.Epochs; epoch++ {
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		loss = 0
		totalW := 0.0
		for _, i := range order {
			s := samples[i]
			z := 0.0
			for _, f := range s.feats {
				z += w[f]
			}
			p := sigmoid(z)
			pc := math.Min(math.Max(p, 1e-9), 1-1e-9)
			loss -= s.w * (s.y*math.Log(pc) + (1-s.y)*math.Log(1-pc))
			totalW += s.w
			grad := (p - s.y) * s.w
			for _, f := range s.feats {
				gf := grad + cfg.L2*w[f]
				g2[f] += gf * gf
				w[f] -= cfg.LearningRate * gf / (math.Sqrt(g2[f]) + 1e-8)
			}
		}
		if totalW > 0 {
			loss /= totalW
		}
	}
	return &Model{Weights: w}, loss
}

// Train fits a model on the full dataset and reports holdout quality from a
// separate fit that excluded the most recent weeks.
func Train(ds *store.Dataset, cfg Config, now time.Time) (*Model, Metrics) {
	start := time.Now()
	ix := NewIndex(ds)
	rng := rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^0x9e3779b97f4a7c15))
	all := buildSamples(ds, ix, cfg, rng, now)

	var met Metrics
	met.Meals = len(ds.Meals)
	met.Samples = len(all)
	for _, s := range all {
		if s.y == 1 {
			met.Positives++
		}
	}

	// Holdout evaluation: hide the most recent dinners (by count, not by
	// calendar, since logging can be sparse) and replay them.
	var dates []time.Time
	for _, h := range ds.History {
		if d, err := store.ParseDate(h.Date); err == nil {
			dates = append(dates, d)
		}
	}
	sort.Slice(dates, func(i, j int) bool { return dates[i].Before(dates[j]) })
	var cutoff time.Time
	if k := max(cfg.HoldoutMin, len(dates)*cfg.HoldoutPct/100); len(dates) > 3*k {
		cutoff = dates[len(dates)-k]
	} else {
		cutoff = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC) // too little data: skip evaluation
	}
	var train []sample
	for _, s := range all {
		if s.date.Before(cutoff) {
			train = append(train, s)
		}
	}
	var holdout []store.HistoryEntry
	for _, h := range ds.History {
		if d, err := store.ParseDate(h.Date); err == nil && !d.Before(cutoff) {
			holdout = append(holdout, h)
		}
	}
	if len(holdout) >= 5 && len(train) >= 50 {
		evalModel, _ := fit(train, cfg, rand.New(rand.NewPCG(cfg.Seed, 1)))
		met.HoldoutEvents, met.HitAt3, met.HitAt10, met.MRR, met.BaselineHit10 = evaluate(evalModel, ix, holdout)
	}

	final, loss := fit(all, cfg, rng)
	met.TrainLogLoss = loss
	met.Features = len(final.Weights)
	met.DurationMS = time.Since(start).Milliseconds()
	return final, met
}

func evaluate(m *Model, ix *Index, holdout []store.HistoryEntry) (n int, hit3, hit10, mrr, base10 float64) {
	for _, h := range holdout {
		d, _ := store.ParseDate(h.Date)
		type cand struct {
			id         int64
			score, pop float64
		}
		var cands []cand
		for id := range ix.Meals {
			if ix.KnownBy(id, d) || id == h.MealID {
				cands = append(cands, cand{id, m.Logit(ix.Features(id, d)), float64(ix.CountBetween(id, d.AddDate(-1, 0, 0), d))})
			}
		}
		rank, baseRank := 1, 1
		var target cand
		for _, c := range cands {
			if c.id == h.MealID {
				target = c
			}
		}
		for _, c := range cands {
			if c.id == h.MealID {
				continue
			}
			if c.score > target.score {
				rank++
			}
			if c.pop > target.pop {
				baseRank++
			}
		}
		n++
		if rank <= 3 {
			hit3++
		}
		if rank <= 10 {
			hit10++
		}
		if baseRank <= 10 {
			base10++
		}
		mrr += 1 / float64(rank)
	}
	if n > 0 {
		f := float64(n)
		hit3, hit10, mrr, base10 = hit3/f, hit10/f, mrr/f, base10/f
	}
	return
}

// Extremes returns the n most positive and n most negative weights.
func (m *Model) Extremes(n int) (top, bottom []Contribution) {
	var all []Contribution
	for f, w := range m.Weights {
		if f != "bias" {
			all = append(all, Contribution{f, w})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Weight > all[j].Weight })
	top = all[:min(n, len(all))]
	for i := len(all) - 1; i >= 0 && len(bottom) < n; i-- {
		if all[i].Weight < 0 {
			bottom = append(bottom, all[i])
		}
	}
	return top, bottom
}
