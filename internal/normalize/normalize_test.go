package normalize

import (
	"testing"
	"time"
)

func TestKeyMergesVariants(t *testing.T) {
	groups := [][]string{
		{"Chicken Tacos", "chicken taco", "  CHICKEN   TACOS ", "Chicken tacos!"},
		{"Mac & Cheese", "mac and cheese", "Mac n Cheese", "Mac 'n' cheese"},
		{"Spaghetti w/ Meatballs", "spaghetti with meatballs", "Spaghetti and meatballs"},
		{"Potatoes au gratin", "potato au gratin"},
		{"Enchiladas (green)", "enchiladas"},
		{"Jalapeño poppers", "jalapeno popper"},
		{"Sandwiches", "sandwich"},
	}
	for _, g := range groups {
		want := Key(g[0])
		for _, v := range g[1:] {
			if got := Key(v); got != want {
				t.Errorf("Key(%q) = %q, want %q (same as %q)", v, got, want, g[0])
			}
		}
	}
	if Key("Hummus") != "hummus" || Key("Couscous") != "couscous" {
		t.Errorf("over-singularized: %q %q", Key("Hummus"), Key("Couscous"))
	}
	if Key("Chicken Curry") == Key("Chicken Tacos") {
		t.Error("distinct meals collided")
	}
}

func TestDisplay(t *testing.T) {
	cases := map[string]string{
		"  chicken   tacos ":       "Chicken Tacos",
		"SPAGHETTI WITH MEATBALLS": "Spaghetti with Meatballs",
		"BLT sandwiches":           "BLT sandwiches", // mixed case kept as typed
		"pho -":                    "Pho",
		"BLT":                      "BLT",
	}
	for in, want := range cases {
		if got := Display(in); got != want {
			t.Errorf("Display(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDate(t *testing.T) {
	want := time.Date(2024, 3, 14, 0, 0, 0, 0, time.UTC)
	for _, s := range []string{"2024-03-14", "3/14/2024", "03/14/2024", "3/14/24", "Mar 14, 2024", "March 14, 2024",
		"Thursday, March 14, 2024", "Thu 3/14/2024", "2024/03/14", "3/14/2024 0:00:00", "14 Mar 2024"} {
		got, ok := Date(s, 0)
		if !ok || !got.Equal(want) {
			t.Errorf("Date(%q) = %v %v", s, got, ok)
		}
	}
	if got, ok := Date("3/14", 2024); !ok || !got.Equal(want) {
		t.Errorf("yearless date = %v %v", got, ok)
	}
	if _, ok := Date("3/14", 0); ok {
		t.Error("yearless date accepted without default year")
	}
	if _, ok := Date("someday", 2024); ok {
		t.Error("garbage parsed")
	}
}

func TestWeekday(t *testing.T) {
	for s, want := range map[string]time.Weekday{"Mon": time.Monday, "tuesday": time.Tuesday, "Thurs": time.Thursday, "SAT": time.Saturday, "Th": time.Thursday} {
		if got, ok := Weekday(s); !ok || got != want {
			t.Errorf("Weekday(%q) = %v %v", s, got, ok)
		}
	}
	for _, s := range []string{"Meal", "Date", "M", "Sundae"} {
		if _, ok := Weekday(s); ok {
			t.Errorf("Weekday(%q) matched", s)
		}
	}
}

func TestSimilarity(t *testing.T) {
	if s := Similarity(Key("chicken alfredo"), Key("chiken alfredo")); s < 0.85 {
		t.Errorf("typo similarity %.2f", s)
	}
	if s := Similarity(Key("beef stir fry"), Key("stir fry beef")); s < 0.99 {
		t.Errorf("reorder similarity %.2f", s)
	}
	if s := Similarity(Key("chicken curry"), Key("beef stew")); s > 0.5 {
		t.Errorf("unrelated similarity %.2f", s)
	}
}

func TestTags(t *testing.T) {
	got := Tags("Soup, Slow Cooker; vegetarian | soup")
	want := []string{"soup", "slow-cooker", "vegetarian"}
	if len(got) != len(want) {
		t.Fatalf("Tags = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Tags = %v", got)
		}
	}
}
