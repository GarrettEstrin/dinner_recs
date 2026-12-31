// Package normalize cleans up free-text meal names and dates as they appear
// in hand-maintained spreadsheets.
package normalize

import (
	"regexp"
	"strings"
	"time"
	"unicode"
)

var (
	nonWord    = regexp.MustCompile(`[^a-z0-9 ]+`)
	spaces     = regexp.MustCompile(`\s+`)
	parenNotes = regexp.MustCompile(`\([^)]*\)|\[[^\]]*\]`)
)

// stopwords are dropped from keys so "Tacos w/ Chicken" == "chicken tacos"
// doesn't need to hold, but "Tacos with chicken" == "Tacos w chicken" does.
var stopwords = map[string]bool{"the": true, "a": true, "an": true, "with": true, "w": true, "and": true, "n": true, "of": true}

// Key returns the canonical identity of a meal name. Two names with the same
// key are treated as the same meal.
func Key(name string) string {
	s := strings.ToLower(stripAccents(name))
	s = parenNotes.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "&", " and ")
	s = strings.ReplaceAll(s, "w/", " with ")
	s = strings.ReplaceAll(s, "'", "")
	s = strings.ReplaceAll(s, "’", "")
	s = nonWord.ReplaceAllString(s, " ")
	words := strings.Fields(s)
	out := words[:0]
	for _, w := range words {
		if stopwords[w] {
			continue
		}
		out = append(out, singular(w))
	}
	return strings.Join(out, " ")
}

func singular(w string) string {
	switch {
	case len(w) <= 3:
		return w
	case strings.HasSuffix(w, "ies") && len(w) > 4:
		return w[:len(w)-3] + "y"
	case strings.HasSuffix(w, "oes"):
		return w[:len(w)-2]
	case strings.HasSuffix(w, "ches"), strings.HasSuffix(w, "shes"):
		return w[:len(w)-2]
	case strings.HasSuffix(w, "ss"), strings.HasSuffix(w, "us"), strings.HasSuffix(w, "is"):
		return w
	case strings.HasSuffix(w, "s"):
		return w[:len(w)-1]
	}
	return w
}

// Display tidies a name for showing to a human: trims, collapses whitespace,
// and title-cases it if it was typed all-lower or all-upper.
func Display(name string) string {
	s := strings.TrimSpace(spaces.ReplaceAllString(name, " "))
	s = strings.Trim(s, " -–—.,;:")
	// Title-case text typed all-lower or ALL-CAPS, but leave a lone
	// all-caps word alone: it's probably an acronym ("BLT").
	if s == strings.ToLower(s) || (s == strings.ToUpper(s) && strings.Contains(s, " ")) {
		s = titleCase(strings.ToLower(s))
	}
	return s
}

var smallWords = map[string]bool{"and": true, "with": true, "w/": true, "of": true, "a": true, "the": true, "in": true, "on": true, "or": true}

func titleCase(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		if i > 0 && smallWords[w] {
			continue
		}
		r := []rune(w)
		r[0] = unicode.ToUpper(r[0])
		words[i] = string(r)
	}
	return strings.Join(words, " ")
}

// Label normalizes a category value such as a cuisine, protein or tag.
func Label(s string) string {
	s = strings.ToLower(strings.TrimSpace(stripAccents(s)))
	s = nonWord.ReplaceAllString(s, " ")
	return strings.Join(strings.Fields(s), "-")
}

// Tags splits a tag cell ("Soup, Slow cooker; vegetarian") into normalized labels.
func Tags(s string) []string {
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == '|' || r == '/' })
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		if l := Label(p); l != "" && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	return out
}

func stripAccents(s string) string {
	r := strings.NewReplacer(
		"á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a",
		"é", "e", "è", "e", "ê", "e", "ë", "e",
		"í", "i", "ì", "i", "î", "i", "ï", "i",
		"ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o",
		"ú", "u", "ù", "u", "û", "u", "ü", "u",
		"ñ", "n", "ç", "c",
		"Á", "A", "É", "E", "Í", "I", "Ó", "O", "Ú", "U", "Ñ", "N",
	)
	return r.Replace(s)
}

var dateLayouts = []string{
	"2006-01-02",
	"1/2/2006", "01/02/2006", "1/2/06", "01/02/06",
	"2006/1/2", "2006/01/02",
	"1-2-2006", "01-02-2006",
	"Jan 2, 2006", "January 2, 2006", "Jan 2 2006", "January 2 2006",
	"2 Jan 2006", "2 January 2006",
	"Mon, Jan 2, 2006", "Monday, January 2, 2006", "Mon 1/2/2006", "Monday 1/2/2006",
	"Mon, 1/2/2006", "Monday, 1/2/2006",
	"2006-01-02 15:04:05", "1/2/2006 15:04:05",
}

// Date parses the many ways a spreadsheet cell might hold a date. Dates
// without a year ("3/14", "Mar 14") take defaultYear.
func Date(s string, defaultYear int) (time.Time, bool) {
	s = strings.TrimSpace(spaces.ReplaceAllString(s, " "))
	if s == "" {
		return time.Time{}, false
	}
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return dateOnly(t), true
		}
	}
	if defaultYear > 0 {
		for _, l := range []string{"1/2", "01/02", "Jan 2", "January 2", "Mon 1/2", "Mon, Jan 2", "Monday, January 2"} {
			if t, err := time.Parse(l, s); err == nil {
				return time.Date(defaultYear, t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), true
			}
		}
	}
	return time.Time{}, false
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// Weekday recognizes a weekday column header ("Mon", "Tuesday", "thurs").
func Weekday(s string) (time.Weekday, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) < 2 {
		return 0, false
	}
	for d := time.Sunday; d <= time.Saturday; d++ {
		full := strings.ToLower(d.String())
		if s == full || (len(s) >= 3 && strings.HasPrefix(full, s)) || (s == "tu" && d == time.Tuesday) || (s == "th" && d == time.Thursday) {
			return d, true
		}
	}
	return 0, false
}

// Similarity returns a 0..1 score of how alike two keys are, combining edit
// distance with word overlap so both typos and reordered words are caught.
func Similarity(a, b string) float64 {
	if a == b {
		return 1
	}
	if a == "" || b == "" {
		return 0
	}
	ra, rb := []rune(a), []rune(b)
	maxLen := max(len(ra), len(rb))
	edit := 1 - float64(levenshtein(ra, rb))/float64(maxLen)

	wa, wb := strings.Fields(a), strings.Fields(b)
	set := map[string]int{}
	for _, w := range wa {
		set[w] |= 1
	}
	for _, w := range wb {
		set[w] |= 2
	}
	inter := 0
	for _, v := range set {
		if v == 3 {
			inter++
		}
	}
	jaccard := float64(inter) / float64(len(set))
	return max(edit, jaccard)
}

func levenshtein(a, b []rune) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
