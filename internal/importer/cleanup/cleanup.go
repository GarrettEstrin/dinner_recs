// Package cleanup turns free-text dinner entries from the household sheets
// into canonical meals (or "no home cooking" markers) using a reviewed
// mapping, with fallbacks for spellings and side dishes it hasn't seen.
package cleanup

import (
	"bufio"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"dinnerrecs/internal/normalize"
)

// data holds the committed examples (*.example.txt) and, when present, the
// household's own git-ignored meal_map.txt and meals.txt, which win.
//
//go:embed data
var data embed.FS

// dataFile returns data/<name>.txt if it exists, else data/<name>.example.txt.
func dataFile(name string) (content string, example bool) {
	if b, err := fs.ReadFile(data, "data/"+name+".txt"); err == nil {
		return string(b), false
	}
	b, err := fs.ReadFile(data, "data/"+name+".example.txt")
	if err != nil {
		panic(err) // committed with the code
	}
	return string(b), true
}

var warnOnce sync.Once

type Kind int

const (
	Unmapped Kind = iota // not recognized: becomes a new meal as typed
	Meal                 // a known meal
	Skip                 // no home cooking (takeout / out / away / leftovers)
	Vague                // doesn't say what was eaten: ignored
)

type Result struct {
	Kind   Kind
	Meal   string // canonical meal name (Meal / Unmapped)
	Reason string // takeout | out | away | leftovers (Skip)
	How    string // exact | prefix | fuzzy | none
}

type Attrs struct {
	Cuisine, Protein string
	Effort           int
	Tags             []string
}

type Cleaner struct {
	targets map[string]string // key -> target ("!takeout" or meal name)
	keys    []string
	Meals   map[string]Attrs // canonical name -> attributes
}

// Default loads the household's mapping and meal list (data/meal_map.txt,
// data/meals.txt), falling back to the committed examples for either one
// that is missing.
func Default() *Cleaner {
	mapping, ex1 := dataFile("meal_map")
	meals, ex2 := dataFile("meals")
	if ex1 || ex2 {
		warnOnce.Do(func() {
			slog.Warn("using the example meal mapping; add data/meal_map.txt and data/meals.txt in internal/importer/cleanup for your own")
		})
	}
	c, err := New(mapping, meals)
	if err != nil {
		panic(err) // embedded files are validated by tests
	}
	return c
}

// Example loads only the committed example files (for tests and demos).
func Example() *Cleaner {
	mapping, _ := fs.ReadFile(data, "data/meal_map.example.txt")
	meals, _ := fs.ReadFile(data, "data/meals.example.txt")
	c, err := New(string(mapping), string(meals))
	if err != nil {
		panic(err)
	}
	return c
}

func New(mapping, meals string) (*Cleaner, error) {
	c := &Cleaner{targets: map[string]string{}, Meals: map[string]Attrs{}}
	for n, line := range lines(meals) {
		f := strings.Split(line, "|")
		if len(f) != 5 {
			return nil, fmt.Errorf("meals.txt line %d: want 5 fields", n)
		}
		eff, err := strconv.Atoi(strings.TrimSpace(f[3]))
		if err != nil || eff < 1 || eff > 3 {
			return nil, fmt.Errorf("meals.txt line %d: bad effort", n)
		}
		c.Meals[strings.TrimSpace(f[0])] = Attrs{
			Cuisine: normalize.Label(f[1]), Protein: normalize.Label(f[2]), Effort: eff, Tags: normalize.Tags(f[4]),
		}
	}
	for n, line := range lines(mapping) {
		raw, target, ok := strings.Cut(line, "=>")
		if !ok {
			return nil, fmt.Errorf("meal_map.txt line %d: missing =>", n)
		}
		target = strings.TrimSpace(target)
		if !strings.HasPrefix(target, "!") {
			if _, known := c.Meals[target]; !known {
				return nil, fmt.Errorf("meal_map.txt line %d: %q is not in meals.txt", n, target)
			}
		} else if !validSkip[target] {
			return nil, fmt.Errorf("meal_map.txt line %d: unknown marker %q", n, target)
		}
		k := normalize.Key(raw)
		if prev, dup := c.targets[k]; dup && prev != target {
			return nil, fmt.Errorf("meal_map.txt line %d: %q maps to both %q and %q", n, raw, prev, target)
		}
		c.targets[k] = target
	}
	for name := range c.Meals { // a canonical name always maps to itself
		if _, ok := c.targets[normalize.Key(name)]; !ok {
			c.targets[normalize.Key(name)] = name
		}
	}
	for k := range c.targets {
		c.keys = append(c.keys, k)
	}
	return c, nil
}

var validSkip = map[string]bool{"!takeout": true, "!out": true, "!away": true, "!leftovers": true, "!vague": true}

// lines yields non-blank, non-comment lines with their 1-based numbers.
func lines(s string) map[int]string {
	out := map[int]string{}
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for n := 1; sc.Scan(); n++ {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "# ") || l == "#" {
			continue
		}
		out[n] = l
	}
	return out
}

func (c *Cleaner) result(target, how string) Result {
	switch {
	case target == "!vague":
		return Result{Kind: Vague, How: how}
	case strings.HasPrefix(target, "!"):
		return Result{Kind: Skip, Reason: target[1:], How: how}
	}
	return Result{Kind: Meal, Meal: target, How: how}
}

// splitPoints marks where a main dish usually ends and sides begin.
var splitPoints = regexp.MustCompile(`(?i)\s*(,|\+|;|\.\s|\s-\s|\s/\s?|/|\s&\s|\sand\s|\swith\s|\sw/\s?|\sor\s|\(|\?)\s*`)

// Resolve classifies one raw entry.
func (c *Cleaner) Resolve(raw string) Result {
	key := normalize.Key(raw)
	if key == "" {
		return Result{Kind: Vague, How: "none"}
	}
	if t, ok := c.targets[key]; ok {
		return c.result(t, "exact")
	}
	// Main dish before the sides: try ever-shorter prefixes.
	cuts := splitPoints.FindAllStringIndex(raw, -1)
	for i := len(cuts) - 1; i >= 0; i-- {
		prefix := raw[:cuts[i][0]]
		if t, ok := c.targets[normalize.Key(prefix)]; ok && !strings.HasPrefix(t, "!") {
			return c.result(t, "prefix")
		}
	}
	// Typos: closest known entry, on the whole text and then the first part.
	candidates := []string{key}
	if len(cuts) > 0 {
		candidates = append(candidates, normalize.Key(raw[:cuts[0][0]]))
	}
	for _, cand := range candidates {
		best, bestScore := "", 0.0
		for _, k := range c.keys {
			if s := normalize.Similarity(cand, k); s > bestScore {
				best, bestScore = k, s
			}
		}
		if bestScore >= 0.85 && len(cand) >= 4 {
			return c.result(c.targets[best], "fuzzy")
		}
	}
	return Result{Kind: Unmapped, Meal: normalize.Display(raw), How: "none"}
}
