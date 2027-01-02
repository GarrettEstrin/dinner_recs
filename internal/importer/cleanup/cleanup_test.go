package cleanup

import (
	"fmt"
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
	for _, pair := range [][2]string{
		{"data/sides.example.txt", "data/side_map.example.txt"},
		{"data/sides.txt", "data/side_map.txt"},
	} {
		sides, err1 := fs.ReadFile(data, pair[0])
		mapping, err2 := fs.ReadFile(data, pair[1])
		if err1 != nil || err2 != nil {
			t.Logf("%s / %s not present", pair[0], pair[1])
			continue
		}
		if err := (&Cleaner{}).LoadSides(string(sides), string(mapping)); err != nil {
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

func TestSides(t *testing.T) {
	c := Example()
	cases := []struct {
		raw     string
		meal    string
		sides   []string
		unknown []string
	}{
		{"Chili, cornbread, salad", "Chili", []string{"Cornbread", "Salad"}, nil},
		{"Pork chops w/ mashed and brocolli", "Pork Chops", []string{"Mashed Potatoes", "Broccoli"}, nil},
		// The longest phrase wins: "mac and cheese" is one side, not "mac" + "cheese".
		{"Hamburgers with mac and cheese and corn", "Hamburgers", []string{"Mac and Cheese", "Corn on the Cob"}, nil},
		{"Spaghetti and meatballs, garlic bread", "Spaghetti and Meatballs", []string{"Garlic Bread"}, nil},
		{"Pork chops, brocoli", "Pork Chops", []string{"Broccoli"}, nil}, // typo
		{"Beef tacos, cheese, salsa", "Beef Tacos", nil, nil},            // toppings are ignored
		{"Mac and cheese, mac", "Mac and Cheese", nil, nil},              // part of the meal itself
		{"Salmon, quinoa", "Salmon", nil, []string{"quinoa"}},
		{"Pizza", "Pizza", nil, nil},
	}
	for _, tc := range cases {
		r := c.Resolve(tc.raw)
		if r.Kind != Meal || r.Meal != tc.meal {
			t.Errorf("Resolve(%q) = %+v, want meal %s", tc.raw, r, tc.meal)
			continue
		}
		sides, unknown := c.Sides(r.Meal, r.Rest)
		if fmt.Sprint(sides) != fmt.Sprint(tc.sides) || fmt.Sprint(unknown) != fmt.Sprint(tc.unknown) {
			t.Errorf("Sides(%q) = %v unknown %v, want %v unknown %v", tc.raw, sides, unknown, tc.sides, tc.unknown)
		}
	}
	if err := c.LoadSides("Fries | carbs\n", ""); err == nil {
		t.Error("bad kind: expected an error")
	}
	if err := c.LoadSides("Fries | starch\n", "chips => Crisps\n"); err == nil {
		t.Error("unknown side target: expected an error")
	}
}
