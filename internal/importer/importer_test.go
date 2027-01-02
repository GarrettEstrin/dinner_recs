package importer

import (
	"context"
	"strings"
	"testing"

	"dinnerrecs/internal/importer/cleanup"
	"dinnerrecs/internal/store"
	"dinnerrecs/internal/store/storetest"
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	return storetest.New(t)
}

const longCSV = `Dinner Log 2024,,,
,,,
Date,What's for dinner,Protein,Rating
1/2/2024,Chicken Tacos,Chicken,4
1/3/2024,chicken taco ,chicken,
1/4/2024,Leftovers,,
1/5/2024,  SPAGHETTI W/ MEATBALLS,beef,9/10
1/6/2024,-,,
not a date,Pizza,,
1/8/2024,Spaghetti and meatballs,,5
1/8/2024,Spaghetti and meatballs,,
1/9/2024,Pho,,great
`

func TestImportLong(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	dry, err := Import(ctx, s, strings.NewReader(longCSV), Options{DryRun: true, DefaultYear: 2024, Source: "long", Cleaner: cleanup.Example()})
	if err != nil {
		t.Fatal(err)
	}
	if meals, _ := s.Meals(ctx, false); len(meals) != 0 {
		t.Fatalf("dry run wrote %d meals", len(meals))
	}

	rep, err := Import(ctx, s, strings.NewReader(longCSV), Options{DefaultYear: 2024, Source: "long", Cleaner: cleanup.Example()})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	rep.Print(&b)
	t.Log("\n" + b.String())

	if rep.Layout != "long" || rep.HeaderRow != 3 {
		t.Errorf("layout %s header %d", rep.Layout, rep.HeaderRow)
	}
	if rep.Dinners != dry.Dinners || rep.Dinners != 5 {
		t.Errorf("dinners = %d (dry %d), want 5", rep.Dinners, dry.Dinners)
	}
	if rep.Duplicates != 1 || rep.SkippedDays != 1 || rep.Blank != 1 {
		t.Errorf("dups=%d skipped=%d blank=%d", rep.Duplicates, rep.SkippedDays, rep.Blank)
	}
	if len(rep.NewMeals) != 3 {
		t.Errorf("new meals = %v, want tacos, spaghetti, pho", rep.NewMeals)
	}
	if len(rep.Issues) != 2 { // bad date + unparseable rating
		t.Errorf("issues = %+v", rep.Issues)
	}
	if rep.Feedback != 3 {
		t.Errorf("feedback = %d", rep.Feedback)
	}
	meals, _ := s.Meals(ctx, false)
	for _, m := range meals {
		if strings.HasPrefix(m.Name, "Chicken") && m.Protein != "chicken" {
			t.Errorf("protein not filled: %+v", m)
		}
	}

	// Re-import is idempotent.
	again, err := Import(ctx, s, strings.NewReader(longCSV), Options{DefaultYear: 2024, Cleaner: cleanup.Example()})
	if err != nil {
		t.Fatal(err)
	}
	if again.Dinners != 0 || len(again.NewMeals) != 0 {
		t.Errorf("re-import added dinners=%d meals=%v", again.Dinners, again.NewMeals)
	}
}

const wideCSV = `Week of,Mon,Tue,Wed,Thu,Fri,Sat,Sun
1/1/2024,Chili,Chicken tacos,leftovers,Salmon,Pizza,,Pot roast
1/8/2024,chili,Stir fry,Salmon,,pizza,eat out,
`

func TestImportWide(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	rep, err := Import(ctx, s, strings.NewReader(wideCSV), Options{DefaultYear: 2024, Cleaner: cleanup.Example()})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Layout != "wide" || rep.Dinners != 9 || rep.SkippedDays != 2 {
		t.Errorf("layout=%s dinners=%d skipped=%d", rep.Layout, rep.Dinners, rep.SkippedDays)
	}
	hist, _ := s.History(ctx, "", "", 0)
	got := map[string]string{}
	for _, h := range hist {
		got[h.Date] = h.MealName
	}
	// 1/1/2024 is a Monday; Friday is 1/5, Sunday is 1/7.
	if got["2024-01-05"] != "Pizza" || got["2024-01-07"] != "Pot Roast" || got["2024-01-08"] != "Chili" {
		t.Errorf("dates misaligned: %v", got)
	}
}

func TestDuplicatesAndMerge(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	// An empty mapping, so the typo isn't fixed on import and must be merged.
	bare, err := cleanup.New("", "")
	if err != nil {
		t.Fatal(err)
	}
	csv := "Date,Meal\n1/1/2024,Chicken Alfredo\n1/2/2024,Chicken Alfredo\n1/3/2024,Chiken Alfredo\n1/4/2024,Beef Stew\n"
	if _, err := Import(ctx, s, strings.NewReader(csv), Options{Cleaner: bare}); err != nil {
		t.Fatal(err)
	}
	stats, _ := s.MealStats(ctx)
	dups := SuggestDuplicates(stats, 0.8)
	if len(dups) != 1 || dups[0].A.Name != "Chicken Alfredo" || dups[0].B.Name != "Chiken Alfredo" {
		t.Fatalf("dups = %+v", dups)
	}
	if err := s.MergeMeals(ctx, dups[0].B.ID, dups[0].A.ID); err != nil {
		t.Fatal(err)
	}
	// The typo now resolves to the merged meal on future imports.
	rep, err := Import(ctx, s, strings.NewReader("Date,Meal\n2/1/2024,chiken alfredo\n"), Options{Cleaner: bare})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.NewMeals) != 0 {
		t.Errorf("alias not used: %v", rep.NewMeals)
	}
	hist, _ := s.MealHistory(ctx, dups[0].A.ID)
	if len(hist) != 4 {
		t.Errorf("merged history = %d, want 4", len(hist))
	}
}

func TestImportBackfillsSides(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	// First import without sides, as before sides existed.
	if _, err := Import(ctx, s, strings.NewReader("Date,Meal\n1/2/2024,Chili\n"), Options{Cleaner: cleanup.Example()}); err != nil {
		t.Fatal(err)
	}
	// The same dinner with sides: no new dinner, but the sides are attached.
	csv := "Date,Meal\n1/2/2024,\"Chili, cornbread, salad\"\n1/3/2024,\"Pork chops w/ mashed, quinoa\"\n"
	rep, err := Import(ctx, s, strings.NewReader(csv), Options{Cleaner: cleanup.Example()})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Dinners != 1 || rep.Duplicates != 1 || rep.Sides != 3 || rep.UnknownSides["quinoa"] != 1 {
		t.Errorf("dinners=%d dups=%d sides=%d unknown=%v", rep.Dinners, rep.Duplicates, rep.Sides, rep.UnknownSides)
	}
	again, err := Import(ctx, s, strings.NewReader(csv), Options{Cleaner: cleanup.Example()})
	if err != nil {
		t.Fatal(err)
	}
	if again.Sides != 0 || again.Dinners != 0 {
		t.Errorf("re-import added sides=%d dinners=%d", again.Sides, again.Dinners)
	}
	h, _ := s.History(ctx, "2024-01-02", "2024-01-02", 0)
	// Listed starch, veg, salad, bread: salad before cornbread.
	if len(h) != 1 || len(h[0].Sides) != 2 || h[0].Sides[0].Name != "Salad" || h[0].Sides[1].Kind != "bread" {
		t.Errorf("history = %+v", h)
	}
}
