package cleanup

import (
	"io/fs"
	"testing"
)

// The committed examples, and the household's own files when present, must
// load cleanly.
func TestDataFilesValid(t *testing.T) {
	for _, pair := range [][2]string{
		{"data/meal_map.example.txt", "data/meals.example.txt"},
		{"data/meal_map.txt", "data/meals.txt"},
	} {
		mapping, err1 := fs.ReadFile(data, pair[0])
		meals, err2 := fs.ReadFile(data, pair[1])
		if err1 != nil || err2 != nil {
			t.Logf("%s / %s not present", pair[0], pair[1])
			continue
		}
		if _, err := New(string(mapping), string(meals)); err != nil {
			t.Errorf("%s / %s: %v", pair[0], pair[1], err)
		}
	}
	Default() // panics if the combination in use is invalid
}

func TestResolve(t *testing.T) {
	c := Example()
	cases := []struct {
		raw  string
		kind Kind
		want string // meal or skip reason
		how  string
	}{
		{"Pizza", Meal, "Pizza", "exact"},
		{"  PIZZA ", Meal, "Pizza", "exact"},
		{"Take Out", Skip, "takeout", "exact"},
		{"CAMPING", Skip, "away", "exact"},
		{"Leftovers", Skip, "leftovers", "exact"},
		{"Fun Dinner!", Vague, "", "exact"},
		{"Spaghetti w/ meatballs", Meal, "Spaghetti and Meatballs", "exact"},

		{"Chili, cornbread, salad", Meal, "Chili", "prefix"},
		{"tacos and rice", Meal, "Beef Tacos", "prefix"},
		{"Lasagna + caesar salad", Meal, "Lasagna", "prefix"},
		{"Pork chops w/ applesauce", Meal, "Pork Chops", "prefix"},

		{"Chiken Alfredo", Meal, "Chicken Alfredo", "fuzzy"},
		{"lasagnia", Meal, "Lasagna", "fuzzy"},

		{"Shrimp Scampi", Unmapped, "Shrimp Scampi", "none"},
	}
	for _, tc := range cases {
		r := c.Resolve(tc.raw)
		got := r.Meal
		if r.Kind == Skip {
			got = r.Reason
		}
		if r.Kind != tc.kind || got != tc.want || r.How != tc.how {
			t.Errorf("Resolve(%q) = %+v, want kind %d %q via %s", tc.raw, r, tc.kind, tc.want, tc.how)
		}
	}
}

func TestNewRejectsBadFiles(t *testing.T) {
	meals := "Pizza | italian | none | 1 |\n"
	for name, mapping := range map[string]string{
		"unknown meal":   "za => Pizzza\n",
		"unknown marker": "out => !gone\n",
		"missing arrow":  "pizza night\n",
		"conflict":       "za => Pizza\nza => !takeout\n",
	} {
		if _, err := New(mapping, meals); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := New("", "Pizza | italian | none | 7 |\n"); err == nil {
		t.Error("bad effort: expected an error")
	}
}
