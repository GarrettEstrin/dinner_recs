package importer

import (
	"testing"
	"time"
)

func weekTab(name string, days ...string) Sheet {
	rows := [][]string{{"Week", name}, {}, {"Day", "Meal", "Notes"}}
	for i, d := range days {
		rows = append(rows, []string{time.Weekday((i + 1) % 7).String(), d})
	}
	return Sheet{Name: name, Rows: rows}
}

func dates(es []Entry) map[string]string {
	out := map[string]string{}
	for _, e := range es {
		out[e.Date.Format("2006-01-02")] = e.Raw
	}
	return out
}

func TestWeekTabsConventionFromHolidays(t *testing.T) {
	// December 2022 starts on a Thursday. "12-4" with Christmas Eve on
	// Saturday only fits "week containing the 1st" numbering (Dec 19).
	sheets := []Sheet{
		{Name: "Dinner", Rows: [][]string{{"Week", "0"}}}, // template tab
		weekTab("12-4", "Tacos", "", "", "", "Pizza", "Christmas Eve", "Christmas"),
		weekTab("12-3", "Lasagna"),
	}
	es, issues := ReadWeekTabs(sheets, 2022)
	got := dates(es)
	if got["2022-12-24"] != "Christmas Eve" || got["2022-12-19"] != "Tacos" || got["2022-12-12"] != "Lasagna" {
		t.Errorf("dates = %v", got)
	}
	if len(issues) != 1 {
		t.Errorf("issues = %v", issues)
	}

	// December 2023 starts on a Friday. "12-3" with Christmas Eve on Sunday
	// only fits "Nth Monday" numbering (Dec 18).
	es, _ = ReadWeekTabs([]Sheet{weekTab("12-3", "Tacos", "", "", "", "", "", "Christmas Eve")}, 2023)
	if got := dates(es); got["2023-12-24"] != "Christmas Eve" {
		t.Errorf("2023 dates = %v", got)
	}
}

func TestWeekTabsYearRollover(t *testing.T) {
	// The 2021 workbook ran into January 2022, newest tab first.
	sheets := []Sheet{weekTab("1-1", "Chili"), weekTab("12-4", "Ribs"), weekTab("6-1", "Burgers")}
	got := dates(func() []Entry { es, _ := ReadWeekTabs(sheets, 2021); return es }())
	if got["2022-01-03"] != "Chili" {
		t.Errorf("January tab not rolled into 2022: %v", got)
	}
	if got["2021-06-07"] != "Burgers" {
		t.Errorf("June tab misplaced: %v", got)
	}
}

func TestWeekTabsFifthWeekForcesConvention(t *testing.T) {
	// September 2022 has four Mondays, so "9-5" must count from the week of the 1st (Mon Aug 29).
	es, _ := ReadWeekTabs([]Sheet{weekTab("9-5", "Rotisserie chicken")}, 2022)
	if got := dates(es); got["2022-09-26"] != "Rotisserie chicken" {
		t.Errorf("dates = %v", got)
	}
}
