package app

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"dinnerrecs/internal/recommend"
	"dinnerrecs/internal/store"
	"dinnerrecs/internal/store/storetest"
)

// synthHistory simulates a household with real habits: pizza most Fridays,
// soups mostly in winter, quick meals on weeknights, a long tail of others.
func synthHistory(t *testing.T, s *store.Store, start, end time.Time) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(7, 7))
	quick := []string{"Tacos", "Stir Fry", "Quesadillas", "Pasta Primavera", "Fried Rice", "BLT", "Breakfast for Dinner"}
	soups := []string{"Chili", "Chicken Noodle Soup", "Minestrone", "Pho"}
	weekend := []string{"Pot Roast", "Lasagna", "Grilled Salmon", "Homemade Ramen", "BBQ Ribs"}
	tail := []string{"Curry", "Enchiladas", "Meatloaf", "Burgers", "Gnocchi", "Pad Thai", "Shakshuka", "Fajitas", "Risotto", "Jambalaya"}
	set := func(name, cuisine, protein string, effort int, tags string) {
		id, _, err := s.EnsureMeal(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		m, _ := s.Meal(ctx, id)
		m.Cuisine, m.Protein, m.Effort = cuisine, protein, effort
		if tags != "" {
			m.Tags = []string{tags}
		}
		m.Active = true
		if err := s.UpdateMeal(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	set("Pizza", "italian", "", 2, "")
	for _, n := range quick {
		set(n, "", "", 1, "")
	}
	for _, n := range soups {
		set(n, "", "", 2, "soup")
	}
	for _, n := range weekend {
		set(n, "", "", 3, "")
	}
	for _, n := range tail {
		set(n, "", "", 2, "")
	}
	pick := func(xs []string) string { return xs[rng.IntN(len(xs))] }
	for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
		var meal string
		winter := d.Month() >= time.November || d.Month() <= time.February
		r := rng.Float64()
		switch wd := d.Weekday(); {
		case wd == time.Friday && r < 0.8:
			meal = "Pizza"
		case winter && r < 0.45:
			meal = pick(soups)
		case (wd == time.Saturday || wd == time.Sunday) && r < 0.7:
			meal = pick(weekend)
		case wd >= time.Monday && wd <= time.Thursday && r < 0.7:
			meal = pick(quick)
		default:
			meal = pick(tail)
		}
		if err := s.RecordOther(ctx, store.FormatDate(d), meal); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEndToEnd(t *testing.T) {
	ctx := context.Background()
	s := storetest.New(t)
	a := New(s)

	today := Today()
	synthHistory(t, s, today.AddDate(-2, 0, 0), today)

	v, met, err := a.Train(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("v%d %s", v, met)
	if met.HoldoutEvents < 50 {
		t.Fatalf("holdout too small: %d", met.HoldoutEvents)
	}
	// 27 meals; random would give hit@3 ≈ 0.11. The habits are strong.
	if met.HitAt3 < 0.25 || met.HitAt10 <= met.BaselineHit10 {
		t.Errorf("model did not learn the habits: %s", met)
	}

	// Plan next week.
	ws := recommend.WeekStart(today).AddDate(0, 0, 7)
	if err := a.PlanWeek(ctx, ws, false); err != nil {
		t.Fatal(err)
	}
	p, err := s.PlanForWeek(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Options) != 21 {
		t.Fatalf("options = %d, want 21", len(p.Options))
	}
	seen := map[int64]bool{}
	for _, o := range p.Options {
		if seen[o.MealID] {
			t.Errorf("meal %s repeated in week", o.MealName)
		}
		seen[o.MealID] = true
		t.Logf("%s %d %-22s %.2f  %s", o.Date[5:], o.Slot, o.MealName, o.Score, o.Reason)
	}
	fri := store.FormatDate(ws.AddDate(0, 0, 4))
	for _, o := range p.Options {
		if o.Date == fri && o.Slot == 1 && o.MealName != "Pizza" {
			t.Errorf("Friday best bet = %s, want Pizza", o.MealName)
		}
	}

	// Pick, pass over, rate, retrain, reroll.
	var first store.Option
	for _, o := range p.Options {
		if o.Slot == 2 {
			first = o
			break
		}
	}
	if _, err := s.ChooseOption(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	f := false
	if err := s.SaveFeedback(ctx, store.Feedback{MealID: first.MealID, Date: first.Date, Rating: 1, MakeAgain: &f}); err != nil {
		t.Fatal(err)
	}
	ds, _ := s.LoadDataset(ctx)
	rejected := 0
	for _, e := range ds.Options {
		if e.DayDone && !e.Chosen {
			rejected++
		}
	}
	if rejected != 2 {
		t.Errorf("passed-over options = %d, want 2", rejected)
	}
	if _, _, err := a.Train(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.PlanWeek(ctx, ws, true); err != nil {
		t.Fatal(err)
	}
	p2, _ := s.PlanForWeek(ctx, ws)
	for _, o := range p2.Options {
		if o.Date == first.Date && o.ID != first.ID && fmt.Sprint(o.MealID) == fmt.Sprint(first.MealID) {
			t.Error("decided day was regenerated")
		}
	}
	kept := false
	for _, o := range p2.Options {
		if o.ID == first.ID && o.Chosen {
			kept = true
		}
	}
	if !kept {
		t.Error("chosen option lost on regenerate")
	}
	mon := ws
	before, _ := s.PlanForWeek(ctx, ws)
	if err := a.RerollDay(ctx, mon); err != nil {
		t.Fatal(err)
	}
	after, _ := s.PlanForWeek(ctx, ws)
	old := map[int64]bool{}
	for _, o := range before.Options {
		if o.Date == store.FormatDate(mon) {
			old[o.MealID] = true
		}
	}
	for _, o := range after.Options {
		if o.Date == store.FormatDate(mon) && old[o.MealID] {
			t.Errorf("reroll kept %s", o.MealName)
		}
	}
}

func TestColdStart(t *testing.T) {
	ctx := context.Background()
	s := storetest.New(t)
	a := New(s)
	if _, _, err := a.Train(ctx); err != nil {
		t.Fatalf("training with no data: %v", err)
	}
	if err := a.PlanWeek(ctx, Today(), false); err == nil {
		t.Error("expected an error planning with no meals")
	}
	for _, n := range []string{"A", "B", "C", "D"} {
		s.EnsureMeal(ctx, "Meal "+n)
	}
	if err := a.PlanWeek(ctx, Today().AddDate(0, 0, 7), false); err != nil {
		t.Fatalf("planning with few meals: %v", err)
	}
}

func TestNextRun(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, loc) // Monday
	if got := nextRun(now, time.Sunday, 3); !got.Equal(time.Date(2026, 12, 20, 3, 0, 0, 0, loc)) {
		t.Errorf("nextRun = %v", got)
	}
	if got := nextRun(now, time.Monday, 11); !got.Equal(time.Date(2026, 12, 14, 11, 0, 0, 0, loc)) {
		t.Errorf("same-day nextRun = %v", got)
	}
	if got := nextRun(now, time.Monday, 9); !got.Equal(time.Date(2026, 12, 21, 9, 0, 0, 0, loc)) {
		t.Errorf("past-hour nextRun = %v", got)
	}
}
