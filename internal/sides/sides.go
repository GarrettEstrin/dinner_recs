// Package sides suggests side dishes for planned dinners from how often each
// side was served with each meal, the meal's hand-picked usual sides, and
// variety across the week. It is separate from the main-dish model: sides
// don't change which meals are suggested.
package sides

import (
	"hash/fnv"
	"math"
	"math/rand/v2"
	"sort"
	"time"

	"dinnerrecs/internal/store"
)

type Config struct {
	HalfLifeDays float64 // older pairings count less
	UsualWeight  float64 // pseudo-count for each of a meal's usual sides
	PriorWeight  float64 // weight of a side's overall popularity
	MinShare     float64 // meals served with sides less often than this get none...
	MinCooks     int     // ...once there are at least this many cooks to judge by
	MaxSides     int
	WeekRepeat   float64 // score factor per earlier use of the side this week
	RecentDays   int     // sides served within this many days before...
	RecentFactor float64 // ...are scaled by this
	SameKind     float64 // factor for a second side of the same kind
}

func DefaultConfig() Config {
	return Config{HalfLifeDays: 540, UsualWeight: 3, PriorWeight: 0.5, MinShare: 0.3, MinCooks: 3, MaxSides: 2,
		WeekRepeat: 0.5, RecentDays: 3, RecentFactor: 0.4, SameKind: 0.1}
}

// Context is what's already on the table around the days being planned.
type Context struct {
	Used   map[int64]int         // side -> times already planned or served this week
	Served map[int64][]time.Time // side -> dates it was actually served
}

type Suggester struct {
	cfg   Config
	data  *store.SideData
	sides map[int64]store.Side
	pair  map[int64]map[int64]float64 // meal -> side -> decayed count
	pop   map[int64]float64           // side -> share of all decayed servings
	usual map[int64]map[int64]bool
}

func New(cfg Config, d *store.SideData, today time.Time) *Suggester {
	s := &Suggester{cfg: cfg, data: d, sides: map[int64]store.Side{}, pair: map[int64]map[int64]float64{},
		pop: map[int64]float64{}, usual: map[int64]map[int64]bool{}}
	for _, x := range d.Sides {
		s.sides[x.ID] = x
	}
	total := 0.0
	for _, sv := range d.Served {
		t, err := store.ParseDate(sv.Date)
		if err != nil {
			continue
		}
		w := math.Exp2(-today.Sub(t).Hours() / 24 / cfg.HalfLifeDays)
		if s.pair[sv.MealID] == nil {
			s.pair[sv.MealID] = map[int64]float64{}
		}
		s.pair[sv.MealID][sv.SideID] += w
		s.pop[sv.SideID] += w
		total += w
	}
	for id := range s.pop {
		s.pop[id] /= total
	}
	for m, ids := range d.Usual {
		s.usual[m] = map[int64]bool{}
		for _, id := range ids {
			s.usual[m][id] = true
		}
	}
	return s
}

// Count is how many sides to suggest with a meal.
func (s *Suggester) Count(mealID int64) int {
	if s.data.NoSides[mealID] {
		return 0
	}
	cooks, with := s.data.Cooks[mealID], s.data.WithSides[mealID]
	typical := 0
	if with > 0 {
		typical = int(math.Round(float64(s.data.SideCount[mealID]) / float64(with)))
	}
	if len(s.usual[mealID]) > 0 {
		// Hand-picked sides are always suggested, in the meal's usual number.
		return clamp(max(typical, min(len(s.usual[mealID]), s.cfg.MaxSides)), 1, s.cfg.MaxSides)
	}
	if with == 0 || (cooks >= s.cfg.MinCooks && float64(with)/float64(cooks) < s.cfg.MinShare) {
		return 0
	}
	return clamp(typical, 1, s.cfg.MaxSides)
}

func clamp(v, lo, hi int) int { return max(lo, min(hi, v)) }

type cand struct {
	id    int64
	score float64
	usual bool // hand-picked for this meal: chosen before learned sides
}

// For suggests sides for one meal on date. greedy takes the best-scoring
// sides; otherwise they're sampled in proportion to their score, so other
// options vary.
func (s *Suggester) For(mealID int64, date time.Time, ctx Context, greedy bool) []store.Side {
	k := s.Count(mealID)
	if k == 0 {
		return nil
	}
	var cands []cand
	seen := map[int64]bool{}
	add := func(id int64, base float64, usual bool) {
		x, ok := s.sides[id]
		if !ok || !x.Active || seen[id] {
			return
		}
		seen[id] = true
		sc := base + s.cfg.PriorWeight*s.pop[id]
		sc *= math.Pow(s.cfg.WeekRepeat, float64(ctx.Used[id]))
		for _, d := range ctx.Served[id] {
			if gap := date.Sub(d).Hours() / 24; gap > 0 && gap <= float64(s.cfg.RecentDays) {
				sc *= s.cfg.RecentFactor
				break
			}
		}
		cands = append(cands, cand{id, sc, usual})
	}
	for id := range s.usual[mealID] {
		add(id, s.cfg.UsualWeight+s.pair[mealID][id], true)
	}
	for id, w := range s.pair[mealID] {
		add(id, w, false)
	}
	// Stable order before any randomness, so results are reproducible.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].usual != cands[j].usual {
			return cands[i].usual
		}
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].id < cands[j].id
	})
	h := fnv.New64a()
	h.Write([]byte(store.FormatDate(date)))
	rng := rand.New(rand.NewPCG(h.Sum64(), uint64(mealID)))

	var out []store.Side
	for len(out) < k && len(cands) > 0 {
		// Usual sides come first (cands is sorted so they lead the slice).
		pool := cands
		if cands[0].usual {
			n := 0
			for n < len(cands) && cands[n].usual {
				n++
			}
			pool = cands[:n]
		}
		i := 0
		if !greedy {
			i = pick(rng, pool)
		}
		chosen := s.sides[cands[i].id]
		out = append(out, chosen)
		cands = append(cands[:i], cands[i+1:]...)
		for j := range cands {
			if s.sides[cands[j].id].Kind == chosen.Kind {
				cands[j].score *= s.cfg.SameKind
			}
		}
		sort.SliceStable(cands, func(a, b int) bool {
			if cands[a].usual != cands[b].usual {
				return cands[a].usual
			}
			return cands[a].score > cands[b].score
		})
	}
	// Starch, veg, salad, bread, other: the order people say them in.
	sort.SliceStable(out, func(i, j int) bool { return kindRank(out[i].Kind) < kindRank(out[j].Kind) })
	return out
}

func pick(rng *rand.Rand, cands []cand) int {
	total := 0.0
	for _, c := range cands {
		total += c.score
	}
	if total <= 0 {
		return 0
	}
	r := rng.Float64() * total
	for i, c := range cands {
		if r -= c.score; r < 0 {
			return i
		}
	}
	return len(cands) - 1
}

func kindRank(k string) int {
	for i, x := range store.SideKinds {
		if x == k {
			return i
		}
	}
	return len(store.SideKinds)
}

// Fill sets Sides on each option. Slot 1 (the best bet) gets the most likely
// sides and counts toward the week's variety; other slots are sampled.
func (s *Suggester) Fill(opts []store.Option, ctx Context) {
	if ctx.Used == nil {
		ctx.Used = map[int64]int{}
	}
	order := make([]int, len(opts))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		oa, ob := opts[order[a]], opts[order[b]]
		if oa.Date != ob.Date {
			return oa.Date < ob.Date
		}
		return oa.Slot < ob.Slot
	})
	// Options on the same day also avoid repeating each other's sides.
	day := map[string]map[int64]int{}
	for _, i := range order {
		d, err := store.ParseDate(opts[i].Date)
		if err != nil {
			continue
		}
		o := opts[i]
		used := ctx.Used
		if len(day[o.Date]) > 0 {
			used = make(map[int64]int, len(ctx.Used)+len(day[o.Date]))
			for id, n := range ctx.Used {
				used[id] = n
			}
			for id, n := range day[o.Date] {
				used[id] += n
			}
		}
		opts[i].Sides = s.For(o.MealID, d, Context{Used: used, Served: ctx.Served}, o.Slot == 1)
		if day[o.Date] == nil {
			day[o.Date] = map[int64]int{}
		}
		for _, x := range opts[i].Sides {
			day[o.Date][x.ID]++
			if o.Slot == 1 {
				ctx.Used[x.ID]++
			}
		}
	}
}
