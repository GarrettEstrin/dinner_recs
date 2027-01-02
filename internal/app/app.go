// Package app wires the store, model and planner together and runs the
// weekly retrain schedule.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"dinnerrecs/internal/model"
	"dinnerrecs/internal/recommend"
	"dinnerrecs/internal/sides"
	"dinnerrecs/internal/store"
)

type App struct {
	Store      *store.Store
	ModelCfg   model.Config
	RecCfg     recommend.Config
	SideCfg    sides.Config
	KeepModels int

	mu      sync.Mutex // serializes training/planning
	cached  *model.Model
	version int
}

func New(s *store.Store) *App {
	return &App{Store: s, ModelCfg: model.DefaultConfig(), RecCfg: recommend.DefaultConfig(), SideCfg: sides.DefaultConfig(), KeepModels: 30}
}

// Today is the current local date, as a UTC-midnight time for date math.
func Today() time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
}

// Model returns the latest trained model (nil, 0 if none yet).
func (a *App) Model(ctx context.Context) (*model.Model, int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.modelLocked(ctx)
}

func (a *App) modelLocked(ctx context.Context) (*model.Model, int, error) {
	if a.cached != nil {
		return a.cached, a.version, nil
	}
	rec, err := a.Store.LatestModel(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	m, err := model.Unmarshal(rec.Weights)
	if err != nil {
		return nil, 0, err
	}
	a.cached, a.version = m, rec.Version
	return m, rec.Version, nil
}

// Train fits a new model on all data and makes it current.
func (a *App) Train(ctx context.Context) (int, model.Metrics, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ds, err := a.Store.LoadDataset(ctx)
	if err != nil {
		return 0, model.Metrics{}, err
	}
	m, met := model.Train(ds, a.ModelCfg, Today())
	b, err := m.Marshal()
	if err != nil {
		return 0, met, err
	}
	v, err := a.Store.SaveModel(ctx, time.Now(), met, b)
	if err != nil {
		return 0, met, err
	}
	if err := a.Store.PruneModels(ctx, a.KeepModels); err != nil {
		slog.Warn("prune models", "err", err)
	}
	a.cached, a.version = m, v
	slog.Info("trained model", "version", v, "metrics", met.String())
	return v, met, nil
}

// PlanWeek creates options for the week starting weekStart. With force, an
// existing plan is refreshed, but days already decided (picked, logged or
// skipped) and days in the past keep what they have.
func (a *App) PlanWeek(ctx context.Context, weekStart time.Time, force bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	weekStart = recommend.WeekStart(weekStart)
	existing, err := a.Store.PlanForWeek(ctx, weekStart)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if existing != nil && !force {
		return nil
	}
	weekEnd := weekStart.AddDate(0, 0, 6)
	status, err := a.Store.DayStatuses(ctx, store.FormatDate(weekStart), store.FormatDate(weekEnd))
	if err != nil {
		return err
	}
	today := Today()
	var dates []time.Time
	for d := weekStart; !d.After(weekEnd); d = d.AddDate(0, 0, 1) {
		ds := status[store.FormatDate(d)]
		decided := ds != nil && (ds.Dinner != nil || ds.Skipped)
		if !d.Before(today) && !decided {
			dates = append(dates, d)
		}
	}
	if len(dates) == 0 {
		return nil
	}
	exclude := map[int64]bool{}
	if existing != nil {
		redo := map[string]bool{}
		for _, d := range dates {
			redo[store.FormatDate(d)] = true
		}
		for _, o := range existing.Options {
			if !redo[o.Date] {
				exclude[o.MealID] = true
			}
		}
	}
	return a.planDays(ctx, weekStart, dates, exclude)
}

// RerollDay replaces one day's options with fresh ones.
func (a *App) RerollDay(ctx context.Context, date time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	weekStart := recommend.WeekStart(date)
	exclude := map[int64]bool{}
	if p, err := a.Store.PlanForWeek(ctx, weekStart); err == nil {
		for _, o := range p.Options {
			exclude[o.MealID] = true // includes this day's current options, so we get new ones
		}
	}
	return a.planDays(ctx, weekStart, []time.Time{date}, exclude)
}

func (a *App) planDays(ctx context.Context, weekStart time.Time, dates []time.Time, exclude map[int64]bool) error {
	m, v, err := a.modelLocked(ctx)
	if err != nil {
		return err
	}
	ds, err := a.Store.LoadDataset(ctx)
	if err != nil {
		return err
	}
	active := 0
	for _, meal := range ds.Meals {
		if meal.Active {
			active++
		}
	}
	if active == 0 {
		return errors.New("no meals yet: import your history or add a meal first")
	}
	p := recommend.NewPlanner(a.RecCfg, m, ds, uint64(time.Now().UnixNano()))
	// The previous week's undecided days will probably go to their best bet;
	// count those so this week doesn't repeat them.
	if prev, err := a.Store.PlanForWeek(ctx, weekStart.AddDate(0, 0, -7)); err == nil {
		decided := map[string]bool{}
		for _, h := range ds.History {
			decided[h.Date] = true
		}
		for _, o := range prev.Options {
			if o.Slot == 1 && !decided[o.Date] {
				if d, err := store.ParseDate(o.Date); err == nil && !d.Before(Today()) {
					p.AssumeCooked(o.MealID, d)
				}
			}
		}
	}
	opts := p.Days(dates, exclude)
	if len(opts) == 0 {
		return fmt.Errorf("not enough meals to plan (have %d active)", active)
	}
	if err := a.suggestSides(ctx, weekStart, opts); err != nil {
		return err
	}
	return a.Store.SavePlanDays(ctx, weekStart, v, opts)
}

// suggestSides fills in sides for new options, keeping the week varied
// against dinners already eaten and the best bets of days not being redone.
func (a *App) suggestSides(ctx context.Context, weekStart time.Time, opts []store.Option) error {
	sd, err := a.Store.LoadSideData(ctx)
	if err != nil {
		return err
	}
	if len(sd.Served) == 0 && len(sd.Usual) == 0 {
		return nil
	}
	weekEnd := weekStart.AddDate(0, 0, 6)
	sc := sides.Context{Used: map[int64]int{}, Served: map[int64][]time.Time{}}
	hist, err := a.Store.History(ctx, store.FormatDate(weekStart.AddDate(0, 0, -7)), store.FormatDate(weekEnd), 0)
	if err != nil {
		return err
	}
	for _, h := range hist {
		d, _ := store.ParseDate(h.Date)
		for _, x := range h.Sides {
			sc.Served[x.ID] = append(sc.Served[x.ID], d)
			if !d.Before(weekStart) {
				sc.Used[x.ID]++
			}
		}
	}
	redo := map[string]bool{}
	for _, o := range opts {
		redo[o.Date] = true
	}
	if p, err := a.Store.PlanForWeek(ctx, weekStart); err == nil {
		for _, o := range p.Options {
			if o.Slot == 1 && !redo[o.Date] {
				for _, x := range o.Sides {
					sc.Used[x.ID]++
				}
			}
		}
	}
	sides.New(a.SideCfg, sd, Today()).Fill(opts, sc)
	return nil
}

// Weekly runs the retrain-then-plan job.
func (a *App) Weekly(ctx context.Context) error {
	if _, _, err := a.Train(ctx); err != nil {
		return fmt.Errorf("train: %w", err)
	}
	today := Today()
	// Plan the upcoming week; if it's early in the week, make sure the
	// current week is covered too.
	if err := a.PlanWeek(ctx, today, false); err != nil {
		return fmt.Errorf("plan current week: %w", err)
	}
	return a.PlanWeek(ctx, recommend.WeekStart(today).AddDate(0, 0, 7), false)
}

// RunScheduler retrains every week at the given weekday/hour (local time) and
// on startup if the latest model is stale or missing. Blocks until ctx ends.
func (a *App) RunScheduler(ctx context.Context, day time.Weekday, hour int) {
	if rec, err := a.Store.LatestModel(ctx); errors.Is(err, store.ErrNotFound) || (err == nil && time.Since(rec.TrainedAt) > 7*24*time.Hour) {
		a.runWeekly(ctx)
	} else if err := a.PlanWeek(ctx, Today(), false); err != nil {
		slog.Warn("startup plan", "err", err)
	}
	for {
		next := nextRun(time.Now(), day, hour)
		slog.Info("next weekly retrain scheduled", "at", next.Format(time.RFC1123))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
			a.runWeekly(ctx)
		}
	}
}

func (a *App) runWeekly(ctx context.Context) {
	if err := a.Weekly(ctx); err != nil {
		slog.Error("weekly job", "err", err)
	}
}

func nextRun(now time.Time, day time.Weekday, hour int) time.Time {
	t := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
	for t.Weekday() != day || !t.After(now) {
		t = t.AddDate(0, 0, 1)
	}
	return t
}
