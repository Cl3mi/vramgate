package bench

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
)

// Admin is the part of the admin API the bench uses; *admin.Client
// satisfies it.
type Admin interface {
	Status(ctx context.Context) (scheduler.Snapshot, error)
	Activate(ctx context.Context, id string, mode state.Mode) error
	Deactivate(ctx context.Context, id string) error
	Standby(ctx context.Context, id string) error
	Swap(ctx context.Context, alias, from, to string) error
}

// Config is one bench run.
type Config struct {
	API     API
	Admin   Admin
	Catalog *catalog.Catalog
	// CatalogFile is hashed into the report when set.
	CatalogFile string
	// Models are ids or aliases; empty means every alias target.
	Models []string
	// Runs counts the requests per measurement, after one uncounted
	// warm-up. ColdRuns counts the measurements that cost a cold load:
	// cold loads and swap rounds (a swap unloads the model it leaves).
	Runs, ColdRuns int
	Disruptive     bool
	Command        string
	Host           Host
	Gateway        Gateway
	Log            *slog.Logger
}

// restoreTimeout bounds putting the deployment back, which may reload
// several models.
const restoreTimeout = 10 * time.Minute

// Run measures the gateway and returns the report. The default mode sends
// requests only to ready models and changes nothing. The disruptive mode
// also unloads, sleeps and swaps, and afterwards restores the modes, the
// aliases and the ready models it started from, also after a failure or a
// cancelled ctx. A request that fails skips that model's measurement; an
// admin call that fails, or ctx, ends the run.
func Run(ctx context.Context, cfg Config) (rep Report, err error) {
	if cfg.Runs < 1 {
		return Report{}, errors.New("runs must be at least 1")
	}
	if cfg.Catalog == nil {
		return Report{}, errors.New("no catalog")
	}
	if cfg.ColdRuns < 1 {
		cfg.ColdRuns = 3
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	before, err := cfg.Admin.Status(ctx)
	if err != nil {
		return Report{}, err
	}
	if before.Swapping != "" {
		return Report{}, fmt.Errorf("alias %s is being swapped: run the bench once the swap is done", before.Swapping)
	}
	rep = Report{
		Version: 1, Started: time.Now().UTC(), Command: cfg.Command, Host: cfg.Host, Gateway: cfg.Gateway,
		Catalog: catalogInfo(cfg, before), Aliases: maps.Clone(before.Aliases), Results: []Result{}, Skipped: []Skip{},
	}
	ids, err := ResolveModels(cfg.Catalog, before, cfg.Models)
	if err != nil {
		return rep, err
	}
	// Last, after the restore: the VRAM the gateway learned during the run,
	// and why the run ended early.
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if snap, serr := cfg.Admin.Status(sctx); serr == nil {
			rep.Catalog = catalogInfo(cfg, snap)
		}
		if err != nil {
			rep.Error = err.Error()
		}
	}()
	if cfg.Disruptive {
		defer func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restoreTimeout)
			defer cancel()
			cfg.Log.Info("restoring modes, aliases and ready models")
			if rerr := Restore(rctx, cfg.Admin, cfg.API, cfg.Catalog, before); rerr != nil {
				err = errors.Join(err, fmt.Errorf("restore: %w", rerr))
			}
		}()
	}
	r := &runner{cfg: cfg, rep: &rep}
	ready := phases(before)
	for _, id := range ids {
		m, _ := cfg.Catalog.Get(id)
		if ready[id] != "ready" && !cfg.Disruptive {
			r.skip(primary(m), id, "not loaded")
			continue
		}
		if err := r.warm(ctx, m); err != nil {
			return rep, err
		}
	}
	if !cfg.Disruptive {
		return rep, nil
	}
	err = r.disruptive(ctx, ids, before)
	return rep, err
}

// disruptive runs the measurements that change the deployment: cold loads,
// sleep and wake, and the swaps of every alias whose target is measured.
func (r *runner) disruptive(ctx context.Context, ids []string, before scheduler.Snapshot) error {
	var models []catalog.Model
	for _, id := range ids {
		m, _ := r.cfg.Catalog.Get(id)
		models = append(models, m)
	}
	for _, m := range models {
		if err := r.cold(ctx, m); err != nil {
			return err
		}
	}
	if err := r.standby(ctx, models); err != nil {
		return err
	}
	for _, alias := range slices.Sorted(maps.Keys(before.Aliases)) {
		if target := before.Aliases[alias]; slices.Contains(ids, target) {
			if err := r.swaps(ctx, alias, target, before); err != nil {
				return err
			}
		}
	}
	return nil
}

// adminErr returns ctx's error when ctx ended, else err.
func adminErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// cold times the first request after an unload, ColdRuns times. The model
// is left on-demand.
func (r *runner) cold(ctx context.Context, m catalog.Model) error {
	var xs []float64
	for range r.cfg.ColdRuns {
		if err := r.cfg.Admin.Deactivate(ctx, m.ID); err != nil {
			return adminErr(ctx, fmt.Errorf("deactivate %s: %w", m.ID, err))
		}
		// Deactivate returns once the mode is set, not once the runtime is
		// gone; an activation meanwhile is refused.
		if err := settle(ctx, r.cfg.Admin, m.ID); err != nil {
			return adminErr(ctx, err)
		}
		if err := r.cfg.Admin.Activate(ctx, m.ID, state.OnDemand); err != nil {
			return adminErr(ctx, fmt.Errorf("activate %s: %w", m.ID, err))
		}
		s, err := r.cfg.API.once(ctx, m)
		if err != nil {
			return r.failed(ctx, "cold_ttfb", m.ID, err)
		}
		xs = append(xs, s.TTFB.Seconds())
	}
	r.result("cold_ttfb", m.ID, "s", xs, "")
	return nil
}

// standby times putting each model with standby_mib to sleep, and the first
// request after it (the wake), Runs times.
func (r *runner) standby(ctx context.Context, models []catalog.Model) error {
	found := false
	for _, m := range models {
		if m.StandbyMiB == 0 {
			continue
		}
		found = true
		if err := r.standbyModel(ctx, m); err != nil {
			return err
		}
	}
	if !found {
		r.skip("standby", "", "no standby_mib")
	}
	return nil
}

func (r *runner) standbyModel(ctx context.Context, m catalog.Model) error {
	// Pinned models stay awake.
	if err := r.cfg.Admin.Activate(ctx, m.ID, state.OnDemand); err != nil {
		return adminErr(ctx, fmt.Errorf("activate %s: %w", m.ID, err))
	}
	var sleep, wake []float64
	for range r.cfg.Runs {
		if _, err := r.cfg.API.once(ctx, m); err != nil {
			return r.failed(ctx, "standby", m.ID, err)
		}
		start := time.Now()
		if err := r.sleep(ctx, m.ID); err != nil {
			return adminErr(ctx, fmt.Errorf("standby %s: %w", m.ID, err))
		}
		sleep = append(sleep, time.Since(start).Seconds())
		s, err := r.cfg.API.once(ctx, m)
		if err != nil {
			return r.failed(ctx, "wake_ttfb", m.ID, err)
		}
		wake = append(wake, ms(s.TTFB))
	}
	r.result("standby", m.ID, "s", sleep, "")
	r.result("wake_ttfb", m.ID, "ms", wake, "")
	return nil
}

// sleep puts id to sleep, retrying while the scheduler still counts the
// request that just finished as in flight.
func (r *runner) sleep(ctx context.Context, id string) error {
	for i := 0; ; i++ {
		err := r.cfg.Admin.Standby(ctx, id)
		if err == nil || i == 20 || !strings.Contains(err.Error(), "in flight") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// second returns another model of m's modality that is not disabled.
func second(cat *catalog.Catalog, snap scheduler.Snapshot, m catalog.Model) (catalog.Model, bool) {
	mode := modes(snap)
	for _, o := range cat.Models {
		if o.ID != m.ID && o.Modality == m.Modality && mode[o.ID] != state.Disabled {
			return o, true
		}
	}
	return catalog.Model{}, false
}

// swaps times swapping alias from target to a second model and back, each
// to a loaded model, ColdRuns rounds; then the swap under load.
func (r *runner) swaps(ctx context.Context, alias, target string, snap scheduler.Snapshot) error {
	if r.cfg.Catalog.Locked(alias) {
		r.skip("swap", alias, "locked alias")
		return nil
	}
	m, _ := r.cfg.Catalog.Get(target)
	o, ok := second(r.cfg.Catalog, snap, m)
	if !ok {
		r.skip("swap", alias, "no second model of its modality")
		r.skip("swap_failed_requests", alias, "no second model of its modality")
		return nil
	}
	var xs []float64
	for range r.cfg.ColdRuns {
		for _, step := range [][2]catalog.Model{{m, o}, {o, m}} {
			d, ok, err := r.swap(ctx, "swap", alias, step[0], step[1])
			if err != nil || !ok {
				return err
			}
			xs = append(xs, ms(d))
		}
	}
	r.result("swap", alias, "ms", xs, "to "+o.ID+" and back")
	return r.swapUnderLoad(ctx, alias, m, o)
}

// swap loads to (so the swap flips to a loaded model) and times the swap.
// ok is false when loading to failed, which is recorded as a skip of name.
func (r *runner) swap(ctx context.Context, name, alias string, from, to catalog.Model) (time.Duration, bool, error) {
	if err := settle(ctx, r.cfg.Admin, to.ID); err != nil {
		return 0, false, adminErr(ctx, err)
	}
	if _, err := r.cfg.API.once(ctx, to); err != nil {
		return 0, false, r.failed(ctx, name, alias, fmt.Errorf("load %s: %w", to.ID, err))
	}
	start := time.Now()
	if err := r.cfg.Admin.Swap(ctx, alias, from.ID, to.ID); err != nil {
		return 0, false, adminErr(ctx, fmt.Errorf("swap %s from %s to %s: %w", alias, from.ID, to.ID, err))
	}
	return time.Since(start), true, nil
}

// loadClients is the number of clients during the swap under load.
const loadClients = 8

// swapUnderLoad swaps alias to o and back while 8 clients send the
// workload to the alias, and counts the requests that failed.
func (r *runner) swapUnderLoad(ctx context.Context, alias string, m, o catalog.Model) error {
	via := m
	via.ID = alias
	done := make(chan struct{})
	var sent, failed atomic.Int64
	var wg sync.WaitGroup
	for range loadClients {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				_, err := r.cfg.API.once(ctx, via)
				if ctx.Err() != nil {
					return
				}
				sent.Add(1)
				if err != nil {
					failed.Add(1)
					r.cfg.Log.Warn("request failed during the swap", "alias", alias, "err", err)
				}
			}
		})
	}
	ok, err := func() (bool, error) {
		for sent.Load() < loadClients {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
		for _, step := range [][2]catalog.Model{{m, o}, {o, m}} {
			if _, ok, err := r.swap(ctx, "swap_failed_requests", alias, step[0], step[1]); err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	}()
	close(done)
	wg.Wait()
	if err != nil || !ok {
		return err
	}
	r.result("swap_failed_requests", alias, "", []float64{float64(failed.Load())},
		fmt.Sprintf("%d clients, %d requests, swapped to %s and back", loadClients, sent.Load(), o.ID))
	return nil
}

// runner collects one run's results.
type runner struct {
	cfg Config
	rep *Report
}

func (r *runner) skip(name, model, reason string) {
	r.cfg.Log.Info("skipped", "measurement", name, "model", model, "reason", reason)
	r.rep.Skipped = append(r.rep.Skipped, Skip{Name: name, Model: model, Reason: reason})
}

func (r *runner) result(name, model, unit string, xs []float64, note string) {
	if len(xs) == 0 {
		return
	}
	res := Result{Name: name, Model: model, Unit: unit, Summary: Summarize(xs), Note: note}
	r.cfg.Log.Info("measured", "measurement", name, "model", model, "p50", res.P50, "unit", unit)
	r.rep.Results = append(r.rep.Results, res)
}

// failed records a failed request as a skip, or returns the error when ctx
// ended.
func (r *runner) failed(ctx context.Context, name, model string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.skip(name, model, "failed: "+err.Error())
	return nil
}

// warm measures a model's workload: one uncounted request, then Runs.
func (r *runner) warm(ctx context.Context, m catalog.Model) error {
	if _, err := r.cfg.API.once(ctx, m); err != nil {
		return r.failed(ctx, primary(m), m.ID, err)
	}
	var samples []sample
	for range r.cfg.Runs {
		s, err := r.cfg.API.once(ctx, m)
		if err != nil {
			return r.failed(ctx, primary(m), m.ID, err)
		}
		samples = append(samples, s)
	}
	collect := func(f func(sample) (float64, bool)) []float64 {
		var xs []float64
		for _, s := range samples {
			if x, ok := f(s); ok {
				xs = append(xs, x)
			}
		}
		return xs
	}
	switch m.Modality {
	case catalog.ModalityChat, catalog.ModalityOCR:
		r.result("ttft", m.ID, "ms", collect(func(s sample) (float64, bool) { return ms(s.TTFB), true }), "")
		decode := collect(func(s sample) (float64, bool) { return s.DecodeRate() })
		if len(decode) == 0 {
			r.skip("decode", m.ID, "fewer than two tokens per answer")
		}
		r.result("decode", m.ID, "tok/s", decode, "")
		r.result("total", m.ID, "ms", collect(func(s sample) (float64, bool) { return ms(s.Total), true }), "")
	default:
		r.result("latency", m.ID, "ms", collect(func(s sample) (float64, bool) { return ms(s.Total), true }), "")
	}
	switch m.Modality {
	case catalog.ModalityASR:
		r.result("rtf", m.ID, "", collect(func(s sample) (float64, bool) { return s.Total.Seconds() / AudioSeconds, true }), "10 s of audio")
	case catalog.ModalityDocument:
		r.result("per_page", m.ID, "s", collect(func(s sample) (float64, bool) {
			return s.Total.Seconds() / float64(s.pages), s.pages > 0
		}), "")
	}
	return nil
}

// sample is one request: for chat and ocr a streamed completion, for the
// other modalities TTFB and Total are the request's latency.
type sample struct {
	Timing
	pages int
}

// once sends m's workload once.
func (a API) once(ctx context.Context, m catalog.Model) (sample, error) {
	var (
		d   time.Duration
		err error
		s   sample
	)
	switch m.Modality {
	case catalog.ModalityChat:
		s.Timing, err = a.Chat(ctx, m.ID, nil)
		return s, err
	case catalog.ModalityOCR:
		s.Timing, err = a.Chat(ctx, m.ID, PNG())
		return s, err
	case catalog.ModalityEmbed:
		d, err = a.Embed(ctx, m.ID)
	case catalog.ModalityRerank:
		d, err = a.Rerank(ctx, m.ID)
	case catalog.ModalityASR:
		d, err = a.Transcribe(ctx, m.ID)
	case catalog.ModalityDocument:
		d, s.pages, err = a.Document(ctx, m.ID)
	default:
		return s, fmt.Errorf("no workload for modality %s", m.Modality)
	}
	s.TTFB, s.Total = d, d
	return s, err
}

// primary is the figure a skipped model's measurement is listed under.
func primary(m catalog.Model) string {
	if m.Modality == catalog.ModalityChat || m.Modality == catalog.ModalityOCR {
		return "ttft"
	}
	return "latency"
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// ResolveModels turns ids and aliases into ids, or returns every alias
// target when names is empty.
func ResolveModels(cat *catalog.Catalog, snap scheduler.Snapshot, names []string) ([]string, error) {
	if len(names) == 0 {
		for _, a := range slices.Sorted(maps.Keys(snap.Aliases)) {
			names = append(names, snap.Aliases[a])
		}
	}
	var ids []string
	for _, n := range names {
		id := n
		if target, ok := snap.Aliases[n]; ok {
			id = target
		}
		if _, ok := cat.Get(id); !ok {
			return nil, fmt.Errorf("unknown model or alias %q", n)
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func catalogInfo(cfg Config, snap scheduler.Snapshot) CatalogInfo {
	info := CatalogInfo{File: cfg.CatalogFile, Models: []ModelInfo{}}
	if cfg.CatalogFile != "" {
		if data, err := os.ReadFile(cfg.CatalogFile); err == nil {
			sum := sha256.Sum256(data)
			info.SHA256 = hex.EncodeToString(sum[:])
		}
	}
	learned := map[string]int{}
	for _, m := range snap.Models {
		learned[m.ID] = m.LearnedMiB
	}
	for _, m := range cfg.Catalog.Models {
		info.Models = append(info.Models, ModelInfo{
			ID: m.ID, Runtime: m.Runtime, Image: m.Image, Revision: m.Revision(),
			EstimateMiB: m.VRAMEstimateMiB, LearnedMiB: learned[m.ID],
		})
	}
	return info
}

func phases(s scheduler.Snapshot) map[string]string {
	out := map[string]string{}
	for _, m := range s.Models {
		out[m.ID] = m.Phase
	}
	return out
}

func modes(s scheduler.Snapshot) map[string]state.Mode {
	out := map[string]state.Mode{}
	for _, m := range s.Models {
		out[m.ID] = m.Mode
	}
	return out
}

// equalState reports whether a and b have the same modes and aliases.
func equalState(a, b scheduler.Snapshot) bool {
	return maps.Equal(modes(a), modes(b)) && maps.Equal(a.Aliases, b.Aliases)
}

// Restore puts the modes and aliases of before back and sends one request
// to every model that was ready and is not. Activations come first, so a
// swap back never targets a disabled model; modes are checked again after
// the swaps, which hand a pinned mode over. Every failure is returned,
// joined, and the remaining steps still run.
func Restore(ctx context.Context, a Admin, api API, cat *catalog.Catalog, before scheduler.Snapshot) error {
	var errs []error
	now, err := a.Status(ctx)
	if err != nil {
		return err
	}
	// Each call waits until its models are not on their way out, which the
	// scheduler would refuse as busy.
	call := func(f func() error, ids ...string) {
		for _, id := range ids {
			if err := settle(ctx, a, id); err != nil {
				errs = append(errs, err)
				return
			}
		}
		errs = append(errs, f())
	}
	cur := modes(now)
	for _, m := range before.Models {
		if m.Mode != state.Disabled && cur[m.ID] != m.Mode {
			call(func() error { return a.Activate(ctx, m.ID, m.Mode) }, m.ID)
		}
	}
	for _, alias := range slices.Sorted(maps.Keys(before.Aliases)) {
		if from, to := now.Aliases[alias], before.Aliases[alias]; from != "" && from != to {
			call(func() error { return a.Swap(ctx, alias, from, to) }, from, to)
		}
	}
	if now, err = a.Status(ctx); err != nil {
		return errors.Join(append(errs, err)...)
	}
	cur = modes(now)
	for _, m := range before.Models {
		switch {
		case cur[m.ID] == m.Mode:
		case m.Mode == state.Disabled:
			call(func() error { return a.Deactivate(ctx, m.ID) }, m.ID)
		default:
			call(func() error { return a.Activate(ctx, m.ID, m.Mode) }, m.ID)
		}
	}
	if now, err = a.Status(ctx); err != nil {
		return errors.Join(append(errs, err)...)
	}
	ph := phases(now)
	for _, m := range before.Models {
		if m.Phase != "ready" || ph[m.ID] == "ready" || m.Mode == state.Disabled {
			continue
		}
		if mod, ok := cat.Get(m.ID); ok {
			if err := settle(ctx, a, m.ID); err != nil {
				errs = append(errs, err)
				continue
			}
			if _, err := api.once(ctx, mod); err != nil {
				errs = append(errs, fmt.Errorf("reload %s: %w", m.ID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// settle waits until id is not on its way out (draining, unloading or
// going to sleep): a request then would be refused instead of loading it.
func settle(ctx context.Context, a Admin, id string) error {
	for {
		snap, err := a.Status(ctx)
		if err != nil {
			return err
		}
		switch phases(snap)[id] {
		case "draining", "unloading", "suspending":
		default:
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
