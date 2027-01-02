package store_test

import (
	"context"
	"testing"
	"time"

	"dinnerrecs/internal/store"
	"dinnerrecs/internal/store/storetest"
)

func TestMergeMealsConflicts(t *testing.T) {
	ctx := context.Background()
	s := storetest.New(t)

	from, _, err := s.EnsureMeal(ctx, "chicken taco")
	if err != nil {
		t.Fatal(err)
	}
	into, created, err := s.EnsureMeal(ctx, "Tacos")
	if err != nil || !created {
		t.Fatalf("EnsureMeal: %v created=%v", err, created)
	}
	if err := store.SetMealAttrs(ctx, s.DB, from, "mexican", "chicken", 1, []string{"weeknight"}); err != nil {
		t.Fatal(err)
	}
	// Both logged on 01-02 (conflict), only `from` on 01-03.
	for _, h := range []struct {
		id   int64
		date string
	}{{from, "2024-01-02"}, {into, "2024-01-02"}, {from, "2024-01-03"}} {
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO history(meal_id, date, source) VALUES($1, $2, 'import')`, h.id, h.date); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []store.Feedback{{MealID: from, Date: "2024-01-02", Rating: 2}, {MealID: into, Date: "2024-01-02", Rating: 5}, {MealID: from, Date: "2024-01-03", Rating: 4}} {
		if err := s.SaveFeedback(ctx, f); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.MergeMeals(ctx, from, into); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Meal(ctx, from); err == nil {
		t.Error("merged meal still exists")
	}
	h, err := s.MealHistory(ctx, into)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 2 || h[0].Date != "2024-01-03" || h[1].Date != "2024-01-02" {
		t.Errorf("history after merge = %+v", h)
	}
	fb, err := s.MealFeedback(ctx, into)
	if err != nil {
		t.Fatal(err)
	}
	if len(fb) != 2 || fb[1].Rating != 5 {
		t.Errorf("feedback after merge = %+v (target's own rating should win)", fb)
	}
	m, err := s.Meal(ctx, into)
	if err != nil {
		t.Fatal(err)
	}
	if m.Cuisine != "mexican" || m.Protein != "chicken" {
		t.Errorf("blank attributes not filled from merged meal: %+v", m)
	}
	// The old spelling now resolves to the target.
	if id, ok, err := store.FindMeal(ctx, s.DB, "Chicken Tacos"); err != nil || !ok || id != into {
		t.Errorf("FindMeal(old spelling) = %d %v %v, want %d", id, ok, err, into)
	}
}

func TestPlansDaysAndModels(t *testing.T) {
	ctx := context.Background()
	s := storetest.New(t)
	a, _, _ := s.EnsureMeal(ctx, "Pizza")
	b, _, _ := s.EnsureMeal(ctx, "Spaghetti")
	week, _ := store.ParseDate("2026-12-28")

	opts := []store.Option{
		{Date: "2026-12-28", Slot: 1, MealID: a, Score: 0.9, Reason: "r1"},
		{Date: "2026-12-28", Slot: 2, MealID: b, Score: 0.5},
	}
	if err := s.SavePlanDays(ctx, week, 1, opts); err != nil {
		t.Fatal(err)
	}
	// Saving the same day again replaces, not duplicates.
	if err := s.SavePlanDays(ctx, week, 2, opts[:1]); err != nil {
		t.Fatal(err)
	}
	p, err := s.PlanForWeek(ctx, week)
	if err != nil {
		t.Fatal(err)
	}
	if p.WeekStart != "2026-12-28" || p.ModelVersion != 2 || len(p.Options) != 1 || p.Options[0].Date != "2026-12-28" {
		t.Fatalf("plan = %+v", p)
	}

	date, err := s.ChooseOption(ctx, p.Options[0].ID)
	if err != nil || date != "2026-12-28" {
		t.Fatalf("ChooseOption = %q, %v", date, err)
	}
	if err := s.SkipDay(ctx, "2026-12-29", "takeout"); err != nil {
		t.Fatal(err)
	}
	if err := s.SkipDay(ctx, "2026-12-29", "out"); err != nil { // upsert
		t.Fatal(err)
	}
	st, err := s.DayStatuses(ctx, "2026-12-28", "2027-01-03")
	if err != nil {
		t.Fatal(err)
	}
	if st["2026-12-28"].Dinner == nil || st["2026-12-28"].Dinner.MealID != a || !st["2026-12-29"].Skipped || st["2026-12-29"].SkipReason != "out" {
		t.Errorf("statuses = %+v %+v", st["2026-12-28"], st["2026-12-29"])
	}
	if h, _ := s.History(ctx, "2026-12-01", "", 0); len(h) != 1 {
		t.Errorf("History(from only) = %d rows, want 1", len(h))
	}
	if h, _ := s.History(ctx, "", "2026-12-27", 0); len(h) != 0 {
		t.Errorf("History(to only) = %d rows, want 0", len(h))
	}

	at := time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if _, err := s.SaveModel(ctx, at, map[string]float64{"hit3": 0.5}, []byte{1, 2, byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PruneModels(ctx, 2); err != nil {
		t.Fatal(err)
	}
	m, err := s.LatestModel(ctx)
	if err != nil || m.Version != 3 || !m.TrainedAt.Equal(at) || m.Weights[2] != 2 || string(m.Metrics) != `{"hit3": 0.5}` {
		t.Errorf("LatestModel = %+v, %v", m, err)
	}
	if hist, _ := s.ModelHistory(ctx, 10); len(hist) != 2 {
		t.Errorf("models after prune = %d, want 2", len(hist))
	}
}

func TestDinnerSides(t *testing.T) {
	ctx := context.Background()
	s := storetest.New(t)
	sideNames := func(xs []store.Side) []string {
		var out []string
		for _, x := range xs {
			out = append(out, x.Name)
		}
		return out
	}
	dinnerSides := func(date string) []string {
		st, err := s.DayStatuses(ctx, date, date)
		if err != nil {
			t.Fatal(err)
		}
		if st[date] == nil || st[date].Dinner == nil {
			return nil
		}
		return sideNames(st[date].Dinner.Sides)
	}

	if err := s.RecordOther(ctx, "2026-12-28", "Steak", []string{"baked potato", "Brussels sprouts", "Baked Potato"}); err != nil {
		t.Fatal(err)
	}
	if got := dinnerSides("2026-12-28"); len(got) != 2 {
		t.Errorf("sides = %v, want 2 (duplicates collapse)", got)
	}
	// Editing replaces; an unknown name becomes a new side.
	if err := s.SetDinnerSides(ctx, "2026-12-28", []string{"Brussels Sprouts", "Creamed Spinach"}); err != nil {
		t.Fatal(err)
	}
	// A side keeps the spelling it was first entered with.
	if got := dinnerSides("2026-12-28"); len(got) != 2 || got[0] != "Brussels sprouts" || got[1] != "Creamed Spinach" {
		t.Errorf("edited sides = %v", got)
	}
	if err := s.SetDinnerSides(ctx, "2026-12-29", []string{"Rice"}); err == nil {
		t.Error("editing sides of a day with no dinner should fail")
	}
	// Clearing the day drops the dinner and its sides.
	if err := s.ClearDay(ctx, "2026-12-28"); err != nil {
		t.Fatal(err)
	}
	var n int
	s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM history_sides`).Scan(&n)
	if n != 0 {
		t.Errorf("history_sides after clear = %d, want 0", n)
	}

	// Usual sides, and the stats that feed the Sides page.
	steak, _, _ := s.EnsureMeal(ctx, "Steak")
	if err := s.SetUsualSides(ctx, steak, []string{"Baked Potato", "Salad"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUsualSides(ctx, steak, []string{"Salad"}); err != nil {
		t.Fatal(err)
	}
	if u, _ := s.UsualSides(ctx, steak); len(u) != 1 || u[0].Name != "Salad" {
		t.Errorf("usual sides = %v, want [Salad]", sideNames(u))
	}
	sd, err := s.LoadSideData(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(sd.Usual[steak]) != 1 || sd.Cooks[steak] != 0 {
		t.Errorf("side data = %+v", sd)
	}
}
