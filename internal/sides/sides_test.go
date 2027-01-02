package sides

import (
	"fmt"
	"testing"
	"time"

	"dinnerrecs/internal/store"
)

const (
	steak int64 = iota + 1
	pizza
	salmon
	newMeal
	burgers
)

const (
	bakedPotato int64 = iota + 1
	mashed
	brussels
	carrots
	fries
	salad
	rice
)

var today = time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)

func fixture() *store.SideData {
	d := &store.SideData{
		Sides: []store.Side{
			{ID: bakedPotato, Name: "Baked Potato", Kind: "starch", Active: true},
			{ID: mashed, Name: "Mashed Potatoes", Kind: "starch", Active: true},
			{ID: brussels, Name: "Brussels Sprouts", Kind: "veg", Active: true},
			{ID: carrots, Name: "Carrots", Kind: "veg", Active: true},
			{ID: fries, Name: "Fries", Kind: "starch", Active: true},
			{ID: salad, Name: "Salad", Kind: "salad", Active: true},
			{ID: rice, Name: "Rice", Kind: "starch", Active: false}, // retired
		},
		Usual: map[int64][]int64{}, Cooks: map[int64]int{}, WithSides: map[int64]int{}, SideCount: map[int64]int{}, NoSides: map[int64]bool{},
	}
	serve := func(meal int64, daysAgo int, sides ...int64) {
		date := store.FormatDate(today.AddDate(0, 0, -daysAgo))
		d.Cooks[meal]++
		if len(sides) > 0 {
			d.WithSides[meal]++
			d.SideCount[meal] += len(sides)
		}
		for _, x := range sides {
			d.Served = append(d.Served, store.ServedSide{MealID: meal, Date: date, SideID: x})
		}
	}
	// Steak: baked potato + a green, nearly always.
	for i := 0; i < 10; i++ {
		serve(steak, 10+i*20, bakedPotato, []int64{brussels, carrots}[i%2])
	}
	serve(steak, 300, mashed, brussels)
	// Pizza: cooked a lot, sides twice.
	for i := 0; i < 20; i++ {
		serve(pizza, 7*i+3)
	}
	serve(pizza, 50, salad)
	serve(pizza, 90, salad)
	// Salmon: only ever with retired rice.
	serve(salmon, 30, rice)
	serve(salmon, 60, rice)
	// Burgers: fries, one side.
	for i := 0; i < 5; i++ {
		serve(burgers, 15+i*30, fries)
	}
	return d
}

func names(xs []store.Side) string {
	var out []string
	for _, x := range xs {
		out = append(out, x.Name)
	}
	return fmt.Sprint(out)
}

func TestCount(t *testing.T) {
	d := fixture()
	s := New(DefaultConfig(), d, today)
	for _, tc := range []struct {
		meal int64
		want int
		why  string
	}{
		{steak, 2, "two sides nearly every time"},
		{burgers, 1, "one side"},
		{pizza, 0, "sides in under 30% of cooks"},
		{newMeal, 0, "no history and no usual sides"},
	} {
		if got := s.Count(tc.meal); got != tc.want {
			t.Errorf("Count(%d) = %d, want %d (%s)", tc.meal, got, tc.want, tc.why)
		}
	}
	d.NoSides[steak] = true
	d.Usual[newMeal] = []int64{salad}
	s = New(DefaultConfig(), d, today)
	if s.Count(steak) != 0 {
		t.Error("no_sides meal still gets sides")
	}
	if s.Count(newMeal) != 1 {
		t.Errorf("meal with one usual side: Count = %d, want 1", s.Count(newMeal))
	}
}

func TestForPairsKindsAndSkipsRetired(t *testing.T) {
	s := New(DefaultConfig(), fixture(), today)
	date := today.AddDate(0, 0, 5)
	got := s.For(steak, date, Context{}, true)
	if len(got) != 2 || got[0].Name != "Baked Potato" || got[1].Kind != "veg" {
		t.Errorf("steak sides = %s, want baked potato and a vegetable", names(got))
	}
	if got := s.For(salmon, date, Context{}, true); len(got) != 0 {
		t.Errorf("salmon sides = %s, want none (its only side is retired)", names(got))
	}
	if got := s.For(pizza, date, Context{}, true); len(got) != 0 {
		t.Errorf("pizza sides = %s, want none", names(got))
	}
	// Deterministic for the same day and meal.
	a := s.For(steak, date, Context{}, false)
	b := s.For(steak, date, Context{}, false)
	if names(a) != names(b) {
		t.Errorf("sampling not reproducible: %s vs %s", names(a), names(b))
	}
}

func TestUsualSidesAndVariety(t *testing.T) {
	d := fixture()
	d.Usual[steak] = []int64{salad}
	s := New(DefaultConfig(), d, today)
	date := today.AddDate(0, 0, 5)
	got := s.For(steak, date, Context{}, true)
	if names(got) != "[Baked Potato Salad]" {
		t.Errorf("with salad as a usual side: %s, want [Baked Potato Salad]", names(got))
	}

	// Baked potato already planned three times this week and eaten
	// yesterday: another starch takes its place, not a second vegetable.
	s = New(DefaultConfig(), fixture(), today)
	ctx := Context{Used: map[int64]int{bakedPotato: 3}, Served: map[int64][]time.Time{bakedPotato: {date.AddDate(0, 0, -1)}}}
	got = s.For(steak, date, ctx, true)
	if names(got) != "[Mashed Potatoes Brussels Sprouts]" {
		t.Errorf("steak sides with baked potato overused = %s, want [Mashed Potatoes Brussels Sprouts]", names(got))
	}
}

func TestFillCountsBestBetsOnly(t *testing.T) {
	s := New(DefaultConfig(), fixture(), today)
	day := func(n int) string { return store.FormatDate(today.AddDate(0, 0, n)) }
	opts := []store.Option{
		{Date: day(1), Slot: 1, MealID: steak},
		{Date: day(1), Slot: 2, MealID: burgers},
		{Date: day(2), Slot: 1, MealID: pizza},
	}
	ctx := Context{Used: map[int64]int{}}
	s.Fill(opts, ctx)
	if len(opts[0].Sides) != 2 || len(opts[1].Sides) != 1 || len(opts[2].Sides) != 0 {
		t.Fatalf("sides = %s / %s / %s", names(opts[0].Sides), names(opts[1].Sides), names(opts[2].Sides))
	}
	if ctx.Used[fries] != 0 || ctx.Used[bakedPotato] != 1 {
		t.Errorf("used = %v: only slot-1 sides should count toward the week", ctx.Used)
	}
}
