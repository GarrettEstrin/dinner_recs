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
	"slices"
	"sort"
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
	Rest   string // text after the main dish (usually sides), for Meal results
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

	sideTargets map[string]string // key -> side name or "!ignore"
	sideKeys    []string
	SideKinds   map[string]string // canonical side name -> kind
}

// SideKindNames are the allowed side kinds, in display order.
var SideKindNames = []string{"starch", "veg", "salad", "bread", "other"}

// Default loads the household's mapping and meal list (data/meal_map.txt,
// data/meals.txt), falling back to the committed examples for either one
// that is missing.
func Default() *Cleaner {
	mapping, ex1 := dataFile("meal_map")
	meals, ex2 := dataFile("meals")
	sides, ex3 := dataFile("sides")
	sideMap, ex4 := dataFile("side_map")
	if ex1 || ex2 || ex3 || ex4 {
		warnOnce.Do(func() {
			slog.Warn("using example meal/side mappings; add your own meal_map.txt, meals.txt, side_map.txt and sides.txt in internal/importer/cleanup/data")
		})
	}
	c, err := New(mapping, meals)
	if err == nil {
		err = c.LoadSides(sides, sideMap)
	}
	if err != nil {
		panic(err) // embedded files are validated by tests
	}
	return c
}

// Example loads only the committed example files (for tests and demos).
func Example() *Cleaner {
	mapping, _ := fs.ReadFile(data, "data/meal_map.example.txt")
	meals, _ := fs.ReadFile(data, "data/meals.example.txt")
	sides, _ := fs.ReadFile(data, "data/sides.example.txt")
	sideMap, _ := fs.ReadFile(data, "data/side_map.example.txt")
	c, err := New(string(mapping), string(meals))
	if err == nil {
		err = c.LoadSides(string(sides), string(sideMap))
	}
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

// LoadSides reads the side list (`name | kind`) and the side mapping
// (`raw => side name` or `raw => !ignore`).
func (c *Cleaner) LoadSides(sides, mapping string) error {
	c.sideTargets, c.sideKeys, c.SideKinds = map[string]string{}, nil, map[string]string{}
	for n, line := range lines(sides) {
		name, kind, ok := strings.Cut(line, "|")
		name, kind = strings.TrimSpace(name), strings.TrimSpace(kind)
		if !ok || name == "" || !slices.Contains(SideKindNames, kind) {
			return fmt.Errorf("sides.txt line %d: want `name | kind` with kind one of %v", n, SideKindNames)
		}
		c.SideKinds[name] = kind
		c.sideTargets[normalize.Key(name)] = name
	}
	for n, line := range lines(mapping) {
		raw, target, ok := strings.Cut(line, "=>")
		if !ok {
			return fmt.Errorf("side_map.txt line %d: missing =>", n)
		}
		target = strings.TrimSpace(target)
		if _, known := c.SideKinds[target]; !known && target != "!ignore" {
			return fmt.Errorf("side_map.txt line %d: %q is not in sides.txt", n, target)
		}
		k := normalize.Key(raw)
		if prev, dup := c.sideTargets[k]; dup && prev != target {
			return fmt.Errorf("side_map.txt line %d: %q maps to both %q and %q", n, raw, prev, target)
		}
		c.sideTargets[k] = target
	}
	for k := range c.sideTargets {
		c.sideKeys = append(c.sideKeys, k)
	}
	sort.Strings(c.sideKeys)
	return nil
}

// Sides picks the sides out of the text that followed a main dish ("baked
// potato, green beans"). Longer phrases win ("mac and cheese" over "mac"),
// then typo-tolerant matches. Text that isn't a known side is returned in
// unknown; sides that are part of the meal's own name are dropped.
func (c *Cleaner) Sides(meal, rest string) (sides, unknown []string) {
	if strings.TrimSpace(rest) == "" || len(c.sideTargets) == 0 {
		return nil, nil
	}
	// Segments between split points, as [start, end) offsets into rest.
	var segs [][2]int
	start := 0
	for _, cut := range splitPoints.FindAllStringIndex(rest, -1) {
		segs = append(segs, [2]int{start, cut[0]})
		start = cut[1]
	}
	segs = append(segs, [2]int{start, len(rest)})
	mealKey := " " + normalize.Key(meal) + " "
	seen := map[string]bool{}
	for i := 0; i < len(segs); {
		if normalize.Key(rest[segs[i][0]:segs[i][1]]) == "" {
			i++
			continue
		}
		matched := false
		for j := len(segs) - 1; j >= i; j-- {
			target, ok := c.sideTargets[normalize.Key(rest[segs[i][0]:segs[j][1]])]
			if !ok {
				continue
			}
			if target != "!ignore" && !seen[target] && !strings.Contains(mealKey, " "+normalize.Key(target)+" ") {
				seen[target] = true
				sides = append(sides, target)
			}
			i, matched = j+1, true
			break
		}
		if matched {
			continue
		}
		text := strings.TrimSpace(rest[segs[i][0]:segs[i][1]])
		if target := c.fuzzySide(normalize.Key(text)); target != "" {
			if target != "!ignore" && !seen[target] {
				seen[target] = true
				sides = append(sides, target)
			}
		} else {
			unknown = append(unknown, text)
		}
		i++
	}
	return sides, unknown
}

func (c *Cleaner) fuzzySide(key string) string {
	if len(key) < 4 {
		return ""
	}
	best, bestScore := "", 0.0
	for _, k := range c.sideKeys {
		if s := normalize.Similarity(key, k); s > bestScore {
			best, bestScore = k, s
		}
	}
	if bestScore < 0.85 {
		return ""
	}
	return c.sideTargets[best]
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
	cuts := splitPoints.FindAllStringIndex(raw, -1)
	if t, ok := c.targets[key]; ok {
		res := c.result(t, "exact")
		// A whole entry mapped by hand can still list sides after the dish
		// ("Hamburger steak, baked potato"): find where that dish ends.
		if res.Kind == Meal {
			for i := len(cuts) - 1; i >= 0; i-- {
				if c.targets[normalize.Key(raw[:cuts[i][0]])] == t {
					res.Rest = raw[cuts[i][1]:]
					break
				}
			}
		}
		return res
	}
	// Main dish before the sides: try ever-shorter prefixes.
	for i := len(cuts) - 1; i >= 0; i-- {
		prefix := raw[:cuts[i][0]]
		if t, ok := c.targets[normalize.Key(prefix)]; ok && !strings.HasPrefix(t, "!") {
			res := c.result(t, "prefix")
			res.Rest = raw[cuts[i][1]:]
			return res
		}
	}
	// Typos: closest known entry, on the whole text and then the first part.
	candidates := []string{key}
	if len(cuts) > 0 {
		candidates = append(candidates, normalize.Key(raw[:cuts[0][0]]))
	}
	for ci, cand := range candidates {
		best, bestScore := "", 0.0
		for _, k := range c.keys {
			if s := normalize.Similarity(cand, k); s > bestScore {
				best, bestScore = k, s
			}
		}
		if bestScore >= 0.85 && len(cand) >= 4 {
			res := c.result(c.targets[best], "fuzzy")
			if ci == 1 && res.Kind == Meal {
				res.Rest = raw[cuts[0][1]:]
			}
			return res
		}
	}
	return Result{Kind: Unmapped, Meal: normalize.Display(raw), How: "none"}
}
