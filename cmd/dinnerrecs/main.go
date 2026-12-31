// Command dinnerrecs plans a week of dinners with a model that retrains weekly.
//
//	dinnerrecs serve                 run the web app + weekly retrain scheduler
//	dinnerrecs import [-commit] f.xlsx…   load history downloaded from Google Sheets (dry run by default)
//	dinnerrecs dupes                 list meals that are probably duplicates
//	dinnerrecs train                 retrain the model now
//	dinnerrecs plan [-force] [date]  generate options for the week containing date
//
// The database is PostgreSQL, given by DATABASE_URL
// (default: the local dev database from `make dev-db`).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // container may have no zoneinfo; TZ env still works

	"dinnerrecs/internal/app"
	"dinnerrecs/internal/importer"
	"dinnerrecs/internal/store"
	"dinnerrecs/internal/web"
)

// devDatabaseURL matches the throwaway server `make dev-db` starts.
const devDatabaseURL = "postgres://dinnerrecs:dinnerrecs@localhost:5432/dinnerrecs?sslmode=disable"

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	level := slog.LevelInfo
	if os.Getenv("DEBUG") != "" {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	dbURL := env("DATABASE_URL", devDatabaseURL)
	cmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	if cmd == "healthcheck" { // for Docker HEALTHCHECK in a shell-less image
		resp, err := http.Get("http://127.0.0.1:" + env("PORT", "8080") + "/healthz")
		if err != nil || resp.StatusCode != 200 {
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	wait := 5 * time.Second
	if cmd == "serve" {
		wait = 90 * time.Second // the database container may still be starting
	}
	s, err := store.Open(ctx, dbURL, wait)
	if err != nil {
		fatal(err)
	}
	defer s.Close()
	a := app.New(s)

	switch cmd {
	case "serve":
		err = serve(ctx, a)
	case "import":
		err = runImport(ctx, s, args)
	case "dupes":
		err = dupes(ctx, s)
	case "train":
		var v int
		v, met, terr := a.Train(ctx)
		if terr == nil {
			fmt.Printf("model v%d\n%s\n", v, met)
		}
		err = terr
	case "plan":
		fs := flag.NewFlagSet("plan", flag.ExitOnError)
		force := fs.Bool("force", false, "regenerate undecided days of an existing plan")
		fs.Parse(args)
		day := app.Today()
		if fs.NArg() > 0 {
			if day, err = store.ParseDate(fs.Arg(0)); err != nil {
				fatal(err)
			}
		}
		err = a.PlanWeek(ctx, day, *force)
	default:
		err = fmt.Errorf("unknown command %q (serve, import, dupes, train, plan)", cmd)
	}
	if err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func serve(ctx context.Context, a *app.App) error {
	day, ok := parseWeekday(env("RETRAIN_DAY", "sunday"))
	if !ok {
		return fmt.Errorf("bad RETRAIN_DAY %q", os.Getenv("RETRAIN_DAY"))
	}
	hour, err := strconv.Atoi(env("RETRAIN_HOUR", "3"))
	if err != nil || hour < 0 || hour > 23 {
		return fmt.Errorf("bad RETRAIN_HOUR %q", os.Getenv("RETRAIN_HOUR"))
	}
	srv, err := web.New(a)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{Addr: ":" + env("PORT", "8080"), Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go a.RunScheduler(ctx, day, hour)
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpSrv.Shutdown(shut)
	}()
	slog.Info("listening", "addr", httpSrv.Addr, "tz", time.Local.String())
	if err := httpSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func parseWeekday(s string) (time.Weekday, bool) {
	for d := time.Sunday; d <= time.Saturday; d++ {
		if strings.EqualFold(d.String(), s) || strings.EqualFold(d.String()[:3], s) {
			return d, true
		}
	}
	return 0, false
}

func runImport(ctx context.Context, s *store.Store, args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	commit := fs.Bool("commit", false, "save to the database (default is a dry run)")
	year := fs.Int("year", time.Now().Year(), "year for dates written without one (weekly-tab workbooks use the year in the file name)")
	skip := fs.String("skip", "", "extra comma-separated cell values meaning 'no home cooking'")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return errors.New("usage: dinnerrecs import [-commit] [-year N] [-skip words] file.xlsx|file.csv...")
	}
	var skipWords []string
	for _, w := range strings.Split(*skip, ",") {
		if w = strings.TrimSpace(w); w != "" {
			skipWords = append(skipWords, w)
		}
	}
	for _, path := range fs.Args() {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		rep, err := importer.ImportFile(ctx, s, path, f, importer.Options{DryRun: !*commit, DefaultYear: *year, Source: filepath.Base(path), SkipWords: skipWords})
		f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		rep.Print(os.Stdout)
		fmt.Println()
	}
	return nil
}

func dupes(ctx context.Context, s *store.Store) error {
	stats, err := s.MealStats(ctx)
	if err != nil {
		return err
	}
	for _, d := range importer.SuggestDuplicates(stats, 0.8) {
		fmt.Printf("%3.0f%%  #%d %q (×%d)  ←  #%d %q (×%d)\n", d.Score*100, d.A.ID, d.A.Name, d.A.Times, d.B.ID, d.B.Name, d.B.Times)
	}
	return nil
}
