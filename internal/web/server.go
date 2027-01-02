// Package web serves the dinner planner UI: the week's options, picking,
// rating, managing meals, imports and model status.
package web

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"dinnerrecs/internal/app"
	"dinnerrecs/internal/importer"
	"dinnerrecs/internal/model"
	"dinnerrecs/internal/normalize"
	"dinnerrecs/internal/recommend"
	"dinnerrecs/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

type Server struct {
	app   *app.App
	pages map[string]*template.Template
}

var funcs = template.FuncMap{
	"weekday": func(s string) string { t, _ := store.ParseDate(s); return t.Weekday().String() },
	"short": func(s string) string {
		t, err := store.ParseDate(s)
		if err != nil {
			return s
		}
		return t.Format("Jan 2")
	},
	"long": func(s string) string {
		t, err := store.ParseDate(s)
		if err != nil {
			return s
		}
		return t.Format("Mon Jan 2, 2006")
	},
	"pct":   func(f float64) string { return fmt.Sprintf("%.0f%%", f*100) },
	"stars": func(n int) string { return strings.Repeat("★", n) + strings.Repeat("☆", 5-n) },
	"seq": func(n int) []int {
		s := make([]int, n)
		for i := range s {
			s[i] = i + 1
		}
		return s
	},
	"join":  strings.Join,
	"f1":    func(f float64) string { return fmt.Sprintf("%.1f", f) },
	"f3":    func(f float64) string { return fmt.Sprintf("%.3f", f) },
	"deref": func(b *bool) bool { return b != nil && *b },
	"isnil": func(b *bool) bool { return b == nil },
	"sidenames": func(xs []store.Side) string {
		names := make([]string, len(xs))
		for i, x := range xs {
			names[i] = strings.ToLower(x.Name)
		}
		return strings.Join(names, " · ")
	},
}

func New(a *app.App) (*Server, error) {
	s := &Server{app: a, pages: map[string]*template.Template{}}
	for _, p := range []string{"week", "meals", "meal", "history", "model", "import", "sides"} {
		t, err := template.New("").Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/"+p+".html")
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", p, err)
		}
		s.pages[p] = t
	}
	// The printable menu is a standalone page (no app chrome).
	t, err := template.New("").Funcs(funcs).ParseFS(assets, "templates/print.html")
	if err != nil {
		return nil, fmt.Errorf("template print: %w", err)
	}
	s.pages["print"] = t
	return s, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := s.app.Store.Ping(ctx); err != nil {
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok"))
	})

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/week/"+store.FormatDate(recommend.WeekStart(app.Today())), http.StatusFound)
	})
	mux.HandleFunc("GET /week/{date}", s.week)
	mux.HandleFunc("POST /week/{date}/generate", s.generate)
	mux.HandleFunc("GET /week/{date}/print", s.printMenu)
	mux.HandleFunc("POST /day/{date}/pick", s.pick)
	mux.HandleFunc("POST /day/{date}/other", s.other)
	mux.HandleFunc("POST /day/{date}/sides", s.daySides)
	mux.HandleFunc("POST /meals/{id}/sides", s.usualSides)
	mux.HandleFunc("GET /sides", s.sidesPage)
	mux.HandleFunc("POST /sides/{id}", s.updateSide)
	mux.HandleFunc("POST /day/{date}/skip", s.skip)
	mux.HandleFunc("POST /day/{date}/clear", s.clear)
	mux.HandleFunc("POST /day/{date}/reroll", s.reroll)
	mux.HandleFunc("POST /feedback", s.feedback)

	mux.HandleFunc("GET /meals", s.meals)
	mux.HandleFunc("POST /meals", s.addMeal)
	mux.HandleFunc("GET /meals/{id}", s.meal)
	mux.HandleFunc("POST /meals/{id}", s.updateMeal)
	mux.HandleFunc("POST /meals/merge", s.mergeMeals)

	mux.HandleFunc("GET /history", s.history)
	mux.HandleFunc("POST /history/{id}/delete", s.deleteHistory)
	mux.HandleFunc("GET /model", s.modelPage)
	mux.HandleFunc("POST /model/train", s.train)
	mux.HandleFunc("GET /import", s.importPage)
	mux.HandleFunc("POST /import", s.doImport)
	return logRequests(mux)
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" && !strings.HasPrefix(r.URL.Path, "/static/") {
			slog.Debug("http", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start))
		}
	})
}

func (s *Server) render(w http.ResponseWriter, page string, data map[string]any) {
	data["Page"] = page
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages[page].ExecuteTemplate(w, "layout", data); err != nil {
		slog.Error("render", "page", page, "err", err)
	}
}

func fail(w http.ResponseWriter, err error) {
	slog.Error("request failed", "err", err)
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// back redirects to the referring page (or fallback) with an optional flash message.
func back(w http.ResponseWriter, r *http.Request, fallback, msg string) {
	target := fallback
	if ref, err := url.Parse(r.Referer()); err == nil && ref.Path != "" && ref.Host == r.Host {
		target = ref.Path
	}
	if msg != "" {
		target += "?msg=" + url.QueryEscape(msg)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func dateParam(r *http.Request) (time.Time, error) { return store.ParseDate(r.PathValue("date")) }

func weekURL(d time.Time) string { return "/week/" + store.FormatDate(recommend.WeekStart(d)) }

// ---- week ----

type dayView struct {
	Date    string
	IsToday bool
	IsPast  bool
	Options []store.Option
	Status  *store.DayStatus
}

func (s *Server) week(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	d, err := dateParam(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ws := recommend.WeekStart(d)
	if !ws.Equal(d) {
		http.Redirect(w, r, weekURL(d), http.StatusFound)
		return
	}
	plan, err := s.app.Store.PlanForWeek(ctx, ws)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		fail(w, err)
		return
	}
	status, err := s.app.Store.DayStatuses(ctx, store.FormatDate(ws), store.FormatDate(ws.AddDate(0, 0, 6)))
	if err != nil {
		fail(w, err)
		return
	}
	today := app.Today()
	var days []dayView
	for i := 0; i < 7; i++ {
		day := ws.AddDate(0, 0, i)
		dv := dayView{Date: store.FormatDate(day), IsToday: day.Equal(today), IsPast: day.Before(today), Status: status[store.FormatDate(day)]}
		if plan != nil {
			for _, o := range plan.Options {
				if o.Date == dv.Date {
					dv.Options = append(dv.Options, o)
				}
			}
		}
		days = append(days, dv)
	}
	unrated, err := s.unrated(ctx, today)
	if err != nil {
		fail(w, err)
		return
	}
	meals, err := s.app.Store.Meals(ctx, false)
	if err != nil {
		fail(w, err)
		return
	}
	var names []string
	for _, m := range meals {
		names = append(names, m.Name)
	}
	sideNames, err := s.sideNames(ctx)
	if err != nil {
		fail(w, err)
		return
	}
	s.render(w, "week", map[string]any{
		"MealNames": names,
		"SideNames": sideNames,
		"Title":     "Week of " + ws.Format("Jan 2"),
		"Week":      store.FormatDate(ws),
		"Prev":      store.FormatDate(ws.AddDate(0, 0, -7)),
		"Next":      store.FormatDate(ws.AddDate(0, 0, 7)),
		"ThisWeek":  ws.Equal(recommend.WeekStart(today)),
		"Plan":      plan,
		"Days":      days,
		"Unrated":   unrated,
		"Msg":       r.URL.Query().Get("msg"),
	})
}

type printDay struct {
	Date  string
	Meal  string // what's for dinner, if chosen
	Sides string
	Off   string // why there's no cooking, if skipped
}

// skipLabels turns the skip reasons the app records into menu wording.
var skipLabels = map[string]string{
	"takeout":   "Takeout",
	"out":       "Eating out",
	"away":      "Away",
	"leftovers": "Leftovers",
}

// printMenu renders the week's chosen dinners as a one-page printable menu.
// Days with nothing chosen get a blank line to write on.
func (s *Server) printMenu(w http.ResponseWriter, r *http.Request) {
	d, err := dateParam(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ws := recommend.WeekStart(d)
	if !ws.Equal(d) {
		http.Redirect(w, r, "/week/"+store.FormatDate(ws)+"/print", http.StatusFound)
		return
	}
	end := ws.AddDate(0, 0, 6)
	status, err := s.app.Store.DayStatuses(r.Context(), store.FormatDate(ws), store.FormatDate(end))
	if err != nil {
		fail(w, err)
		return
	}
	var days []printDay
	for i := 0; i < 7; i++ {
		pd := printDay{Date: store.FormatDate(ws.AddDate(0, 0, i))}
		if st := status[pd.Date]; st != nil {
			switch {
			case st.Dinner != nil:
				pd.Meal = st.Dinner.MealName
				var names []string
				for _, x := range st.Dinner.Sides {
					names = append(names, strings.ToLower(x.Name))
				}
				pd.Sides = joinAnd(names)
			case st.Skipped:
				pd.Off = skipLabels[strings.ToLower(st.SkipReason)]
				if pd.Off == "" {
					pd.Off = st.SkipReason
				}
				if pd.Off == "" {
					pd.Off = "No cooking"
				}
			}
		}
		days = append(days, pd)
	}
	var rng string
	switch {
	case ws.Year() != end.Year():
		rng = ws.Format("January 2, 2006") + " – " + end.Format("January 2, 2006")
	case ws.Month() != end.Month():
		rng = ws.Format("January 2") + " – " + end.Format("January 2, 2006")
	default:
		rng = ws.Format("January 2") + " – " + end.Format("2, 2006")
	}
	s.render(w, "print", map[string]any{
		"Week":  store.FormatDate(ws),
		"Range": rng,
		"Days":  days,
		"Auto":  r.URL.Query().Has("auto"),
	})
}

// joinAnd writes "a", "a and b", "a, b and c".
func joinAnd(xs []string) string {
	switch len(xs) {
	case 0:
		return ""
	case 1:
		return xs[0]
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " and " + xs[len(xs)-1]
}

// splitList splits comma-separated form input, dropping blanks.
func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// sideSelection is the kept checkboxes plus anything typed in "add".
func sideSelection(r *http.Request) []string {
	r.ParseMultipartForm(1 << 20) // parses URL-encoded bodies too
	return append(r.Form["keep"], splitList(r.Form.Get("add"))...)
}

func (s *Server) sideNames(ctx context.Context) ([]string, error) {
	sides, err := s.app.Store.Sides(ctx, true)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(sides))
	for i, x := range sides {
		names[i] = x.Name
	}
	return names, nil
}

func (s *Server) daySides(w http.ResponseWriter, r *http.Request) {
	d, err := dateParam(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	err = s.app.Store.SetDinnerSides(r.Context(), store.FormatDate(d), sideSelection(r))
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "no dinner logged on that day", http.StatusNotFound)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	http.Redirect(w, r, weekURL(d)+"#d-"+store.FormatDate(d), http.StatusSeeOther)
}

func (s *Server) usualSides(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := s.app.Store.Meal(r.Context(), id); err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.app.Store.SetUsualSides(r.Context(), id, sideSelection(r)); err != nil {
		fail(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/meals/%d?msg=%s", id, url.QueryEscape("Usual sides saved")), http.StatusSeeOther)
}

func (s *Server) sidesPage(w http.ResponseWriter, r *http.Request) {
	stats, err := s.app.Store.SideStats(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	s.render(w, "sides", map[string]any{"Title": "Sides", "Sides": stats, "Kinds": store.SideKinds, "Msg": r.URL.Query().Get("msg")})
}

func (s *Server) updateSide(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	x, err := s.app.Store.Side(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	x.Name, x.Kind, x.Active = r.FormValue("name"), r.FormValue("kind"), r.FormValue("active") == "1"
	if err := s.app.Store.UpdateSide(r.Context(), x); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/sides?msg="+url.QueryEscape("Saved "+x.Name), http.StatusSeeOther)
}

// unrated lists recent dinners (last 3 weeks, before this week's view) that have no rating.
func (s *Server) unrated(ctx context.Context, today time.Time) ([]store.HistoryEntry, error) {
	from := store.FormatDate(today.AddDate(0, 0, -21))
	// Today's dinner can be rated once it's evening.
	to := today.AddDate(0, 0, -1)
	if time.Now().Hour() >= 18 {
		to = today
	}
	hist, err := s.app.Store.History(ctx, from, store.FormatDate(to), 0)
	if err != nil {
		return nil, err
	}
	fbs, err := s.app.Store.FeedbackBetween(ctx, from, store.FormatDate(to))
	if err != nil {
		return nil, err
	}
	rated := map[string]bool{}
	for _, f := range fbs {
		rated[fmt.Sprint(f.MealID, f.Date)] = true
	}
	var out []store.HistoryEntry
	for _, h := range hist {
		if h.Source != "import" && !rated[fmt.Sprint(h.MealID, h.Date)] {
			out = append(out, h)
		}
	}
	return out, nil
}

func (s *Server) generate(w http.ResponseWriter, r *http.Request) {
	d, err := dateParam(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.app.PlanWeek(r.Context(), d, r.FormValue("force") == "1"); err != nil {
		http.Redirect(w, r, weekURL(d)+"?msg="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, weekURL(d), http.StatusSeeOther)
}

func (s *Server) pick(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.FormValue("option"), 10, 64)
	date, err := s.app.Store.ChooseOption(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	d, _ := store.ParseDate(date)
	http.Redirect(w, r, weekURL(d)+"#d-"+date, http.StatusSeeOther)
}

func (s *Server) other(w http.ResponseWriter, r *http.Request) {
	d, err := dateParam(r)
	name := strings.TrimSpace(r.FormValue("name"))
	if err != nil || name == "" {
		http.Error(w, "date and meal name required", http.StatusBadRequest)
		return
	}
	if err := s.app.Store.RecordOther(r.Context(), store.FormatDate(d), name, splitList(r.FormValue("sides"))); err != nil {
		fail(w, err)
		return
	}
	http.Redirect(w, r, weekURL(d)+"#d-"+store.FormatDate(d), http.StatusSeeOther)
}

func (s *Server) skip(w http.ResponseWriter, r *http.Request) {
	d, err := dateParam(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.app.Store.SkipDay(r.Context(), store.FormatDate(d), r.FormValue("reason")); err != nil {
		fail(w, err)
		return
	}
	http.Redirect(w, r, weekURL(d)+"#d-"+store.FormatDate(d), http.StatusSeeOther)
}

func (s *Server) clear(w http.ResponseWriter, r *http.Request) {
	d, err := dateParam(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.app.Store.ClearDay(r.Context(), store.FormatDate(d)); err != nil {
		fail(w, err)
		return
	}
	http.Redirect(w, r, weekURL(d)+"#d-"+store.FormatDate(d), http.StatusSeeOther)
}

func (s *Server) reroll(w http.ResponseWriter, r *http.Request) {
	d, err := dateParam(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.app.RerollDay(r.Context(), d); err != nil {
		http.Redirect(w, r, weekURL(d)+"?msg="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, weekURL(d)+"#d-"+store.FormatDate(d), http.StatusSeeOther)
}

func (s *Server) feedback(w http.ResponseWriter, r *http.Request) {
	mealID, _ := strconv.ParseInt(r.FormValue("meal"), 10, 64)
	rating, _ := strconv.Atoi(r.FormValue("rating"))
	f := store.Feedback{MealID: mealID, Date: r.FormValue("date"), Rating: rating, Notes: strings.TrimSpace(r.FormValue("notes"))}
	switch r.FormValue("again") {
	case "yes":
		t := true
		f.MakeAgain = &t
	case "no":
		v := false
		f.MakeAgain = &v
	}
	if _, err := store.ParseDate(f.Date); err != nil || mealID == 0 {
		http.Error(w, "bad feedback", http.StatusBadRequest)
		return
	}
	if err := s.app.Store.SaveFeedback(r.Context(), f); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	back(w, r, "/", "Thanks — saved your rating.")
}

// ---- meals ----

func (s *Server) meals(w http.ResponseWriter, r *http.Request) {
	stats, err := s.app.Store.MealStats(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	q := strings.ToLower(r.URL.Query().Get("q"))
	var shown []store.MealStat
	cuisines, proteins := map[string]bool{}, map[string]bool{}
	for _, m := range stats {
		if m.Cuisine != "" {
			cuisines[m.Cuisine] = true
		}
		if m.Protein != "" {
			proteins[m.Protein] = true
		}
		if q == "" || strings.Contains(strings.ToLower(m.Name), q) {
			shown = append(shown, m)
		}
	}
	dups := importer.SuggestDuplicates(stats, 0.8)
	if len(dups) > 25 {
		dups = dups[:25]
	}
	s.render(w, "meals", map[string]any{
		"Title": "Meals", "Meals": shown, "Total": len(stats), "Q": r.URL.Query().Get("q"),
		"Dups": dups, "Msg": r.URL.Query().Get("msg"),
		"Cuisines": keys(cuisines), "Proteins": keys(proteins),
	})
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (s *Server) addMeal(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		back(w, r, "/meals", "Name required")
		return
	}
	id, created, err := s.app.Store.EnsureMeal(r.Context(), name)
	if err != nil {
		fail(w, err)
		return
	}
	if !created {
		http.Redirect(w, r, fmt.Sprintf("/meals/%d?msg=%s", id, url.QueryEscape("That meal already exists")), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/meals/%d", id), http.StatusSeeOther)
}

func (s *Server) meal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	m, err := s.app.Store.Meal(ctx, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	hist, err := s.app.Store.MealHistory(ctx, id)
	if err != nil {
		fail(w, err)
		return
	}
	fbs, err := s.app.Store.MealFeedback(ctx, id)
	if err != nil {
		fail(w, err)
		return
	}
	all, err := s.app.Store.Meals(ctx, false)
	if err != nil {
		fail(w, err)
		return
	}
	usual, err := s.app.Store.UsualSides(ctx, id)
	if err != nil {
		fail(w, err)
		return
	}
	counts, err := s.app.Store.MealSideCounts(ctx, id)
	if err != nil {
		fail(w, err)
		return
	}
	sideNames, err := s.sideNames(ctx)
	if err != nil {
		fail(w, err)
		return
	}
	// How the current model sees this meal today.
	var explain []string
	var score float64
	if mdl, _, err := s.app.Model(ctx); err == nil && mdl != nil {
		ds, err := s.app.Store.LoadDataset(ctx)
		if err == nil {
			ix := model.NewIndex(ds)
			feats := ix.Features(id, app.Today())
			score = mdl.Score(feats)
			for _, f := range feats {
				if wt := mdl.Weights[f]; wt != 0 {
					explain = append(explain, fmt.Sprintf("%+.2f  %s", wt, f))
				}
			}
			slices.Sort(explain)
		}
	}
	s.render(w, "meal", map[string]any{
		"Title": m.Name, "Meal": m, "History": hist, "Feedback": fbs, "All": all,
		"UsualSides": usual, "SideCounts": counts, "SideNames": sideNames,
		"Score": score, "Explain": explain, "Msg": r.URL.Query().Get("msg"),
	})
}

func (s *Server) updateMeal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	m, err := s.app.Store.Meal(ctx, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if n := strings.TrimSpace(r.FormValue("name")); n != "" {
		m.Name = n
	}
	m.Cuisine = r.FormValue("cuisine")
	m.Protein = r.FormValue("protein")
	if e, err := strconv.Atoi(r.FormValue("effort")); err == nil && e >= 1 && e <= 3 {
		m.Effort = e
	}
	m.Tags = normalize.Tags(r.FormValue("tags"))
	m.Active = r.FormValue("active") == "1"
	m.NoSides = r.FormValue("no_sides") == "1"
	if err := s.app.Store.UpdateMeal(ctx, m); err != nil {
		fail(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/meals/%d?msg=Saved", id), http.StatusSeeOther)
}

func (s *Server) mergeMeals(w http.ResponseWriter, r *http.Request) {
	from, _ := strconv.ParseInt(r.FormValue("from"), 10, 64)
	into, _ := strconv.ParseInt(r.FormValue("into"), 10, 64)
	if err := s.app.Store.MergeMeals(r.Context(), from, into); err != nil {
		back(w, r, "/meals", "Merge failed: "+err.Error())
		return
	}
	if r.FormValue("return") == "meal" {
		http.Redirect(w, r, fmt.Sprintf("/meals/%d?msg=Merged", into), http.StatusSeeOther)
		return
	}
	back(w, r, "/meals", "Merged.")
}

// ---- history ----

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	const per = 100
	all, err := s.app.Store.History(ctx, "", "", 0)
	if err != nil {
		fail(w, err)
		return
	}
	lo, hi := min((page-1)*per, len(all)), min(page*per, len(all))
	s.render(w, "history", map[string]any{
		"Title": "History", "Entries": all[lo:hi], "Total": len(all), "PageNum": page, "PrevPage": page - 1, "NextPage": page + 1,
		"HasNext": hi < len(all), "Msg": r.URL.Query().Get("msg"),
	})
}

func (s *Server) deleteHistory(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.app.Store.DeleteHistory(r.Context(), id); err != nil {
		fail(w, err)
		return
	}
	back(w, r, "/history", "Deleted.")
}

// ---- model ----

func (s *Server) modelPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hist, err := s.app.Store.ModelHistory(ctx, 30)
	if err != nil {
		fail(w, err)
		return
	}
	type row struct {
		store.ModelRecord
		M model.Metrics
	}
	var rows []row
	for _, h := range hist {
		var m model.Metrics
		_ = json.Unmarshal(h.Metrics, &m)
		rows = append(rows, row{h, m})
	}
	// Top weights of the current model, for curiosity and debugging.
	var top, bottom []model.Contribution
	if mdl, _, err := s.app.Model(ctx); err == nil && mdl != nil {
		top, bottom = mdl.Extremes(15)
	}
	s.render(w, "model", map[string]any{"Title": "Model", "Models": rows, "Top": top, "Bottom": bottom, "Msg": r.URL.Query().Get("msg")})
}

func (s *Server) train(w http.ResponseWriter, r *http.Request) {
	v, met, err := s.app.Train(r.Context())
	if err != nil {
		back(w, r, "/model", "Training failed: "+err.Error())
		return
	}
	msg := fmt.Sprintf("Trained model v%d: %s", v, met.String())
	if r.FormValue("replan") == "1" {
		today := app.Today()
		for _, ws := range []time.Time{recommend.WeekStart(today), recommend.WeekStart(today).AddDate(0, 0, 7)} {
			if _, err := s.app.Store.PlanForWeek(r.Context(), ws); err == nil {
				if err := s.app.PlanWeek(r.Context(), ws, true); err != nil {
					msg += " — replan failed: " + err.Error()
				}
			}
		}
		msg += " — undecided days re-planned."
	}
	back(w, r, "/model", msg)
}

// ---- import ----

func (s *Server) importPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, "import", map[string]any{"Title": "Import", "Year": time.Now().Year()})
}

func (s *Server) doImport(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	year, _ := strconv.Atoi(r.FormValue("year"))
	opt := importer.Options{DryRun: r.FormValue("commit") != "1", DefaultYear: year, SkipWords: splitTags(r.FormValue("skipwords"))}
	var reports []*importer.Report
	var errs []string
	for _, fh := range r.MultipartForm.File["files"] {
		f, err := fh.Open()
		if err != nil {
			errs = append(errs, fh.Filename+": "+err.Error())
			continue
		}
		opt.Source = fh.Filename
		rep, err := importer.ImportFile(r.Context(), s.app.Store, fh.Filename, f, opt)
		f.Close()
		if err != nil {
			errs = append(errs, fh.Filename+": "+err.Error())
			continue
		}
		reports = append(reports, rep)
	}
	var buf strings.Builder
	for _, rep := range reports {
		rep.Print(&buf)
		buf.WriteString("\n")
	}
	s.render(w, "import", map[string]any{"Title": "Import", "Year": year, "Output": buf.String(), "Errors": errs,
		"DryRun": opt.DryRun, "SkipWords": r.FormValue("skipwords")})
}

func splitTags(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.ToLower(p))
		}
	}
	return out
}
