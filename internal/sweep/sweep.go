// Package sweep runs unattended periodic housekeeping (designed for launchd
// and systemd timers): single-instance locked, disk-pressure aware, and safe
// against active builds.
package sweep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklmilojevic/metla/internal/clean"
	"github.com/nklmilojevic/metla/internal/config"
	"github.com/nklmilojevic/metla/internal/discover"
	"github.com/nklmilojevic/metla/internal/gitx"
	"github.com/nklmilojevic/metla/internal/remove"
	"github.com/nklmilojevic/metla/internal/scan"
)

// Status values for ItemResult.
const (
	StatusCleaned    = "cleaned"
	StatusWouldClean = "would-clean"
	StatusSkipped    = "skipped"
	StatusFailed     = "failed"
)

// State persists the outcome of the last sweep so periodic runs can honor
// system-cache cooldowns and `metla schedule status` can show recent activity.
type State struct {
	LastRun         time.Time `json:"last_run"`
	LastSystemClean time.Time `json:"last_system_clean,omitzero"`
	LastPressure    bool      `json:"last_pressure"`
	LastFreedKB     int64     `json:"last_freed_kb"`
	LastFreeBefore  uint64    `json:"last_free_before_bytes,omitempty"`
	LastFreeAfter   uint64    `json:"last_free_after_bytes,omitempty"`
	LastPruned      int       `json:"last_pruned"`
	LastRemoved     int       `json:"last_removed"`
	LastCleaned     int       `json:"last_cleaned"`

	LastCleanRun          time.Time   `json:"last_clean_run,omitzero"`
	LastCleanFreedKB      int64       `json:"last_clean_freed_kb,omitempty"`
	LastCleanCount        int         `json:"last_clean_count,omitempty"`
	LastPressureRun       time.Time   `json:"last_pressure_run,omitzero"`
	LastPressureMissed    bool        `json:"last_pressure_missed,omitempty"`
	LastPressureFreeAfter uint64      `json:"last_pressure_free_after_bytes,omitempty"`
	LastPressureTarget    uint64      `json:"last_pressure_target_bytes,omitempty"`
	History               []RunRecord `json:"history,omitempty"`
}

// RunRecord is one full sweep in State.History.
type RunRecord struct {
	At           time.Time `json:"at"`
	FreedKB      int64     `json:"freed_kb"`
	Cleaned      int       `json:"cleaned"`
	Pressure     bool      `json:"pressure,omitempty"`
	TargetMissed bool      `json:"target_missed,omitempty"`
}

// History keeps the full sweeps of the last historyWindow, at most
// historyMax of them (one every 5 minutes under constant disk pressure).
const (
	historyWindow = 24 * time.Hour
	historyMax    = 288
)

// Recent totals the full sweeps of the last 24 hours.
type Recent struct {
	Runs        int   `json:"runs"`
	CleanedRuns int   `json:"cleaned_runs"`
	FreedKB     int64 `json:"freed_kb"`
}

// Recent totals the history entries within the last 24 hours of now.
func (s State) Recent(now time.Time) Recent {
	var r Recent
	for _, h := range s.History {
		if now.Sub(h.At) > historyWindow {
			continue
		}
		r.Runs++
		r.FreedKB += h.FreedKB
		if h.Cleaned > 0 {
			r.CleanedRuns++
		}
	}
	return r
}

// Options controls a single sweep execution.
type Options struct {
	Roots       []string
	Config      *config.Config
	StateDir    string
	DryRun      bool
	ForceSystem bool // bypass system_cooldown
	RemoveSafe  *bool
	ArtifactAge *time.Duration
	LowDiskGB   *int
	// TargetFreeGB overrides sweep.target_free_gb.
	TargetFreeGB *int
	Busy         func(string) []scan.Proc
	// PackageInstalls lists running package installs (see clean.FindOptions).
	PackageInstalls func() []scan.Proc
	PRs             func(ctx context.Context, repoDir, branch string) *scan.PR
	FreeBytesFn     func(string) (uint64, error)
	Now             time.Time
}

// ItemResult records what happened to one cleaned target during a sweep.
type ItemResult struct {
	Kind      clean.Kind `json:"kind"`
	Scope     string     `json:"scope"`
	Dir       string     `json:"dir"`
	TargetDir string     `json:"target_dir"`
	SizeKB    int64      `json:"size_kb"`
	FreedKB   int64      `json:"freed_kb,omitempty"`
	Status    string     `json:"status"`
	Error     string     `json:"error,omitempty"`
}

// Report summarizes everything one sweep run observed or changed.
type Report struct {
	StartedAt       time.Time            `json:"started_at"`
	DurationMs      int64                `json:"duration_ms"`
	DryRun          bool                 `json:"dry_run"`
	SkippedLocked   bool                 `json:"skipped_locked,omitempty"`
	Pressure        bool                 `json:"disk_pressure"`
	SystemRan       bool                 `json:"system_ran"`
	SystemSkipped   string               `json:"system_skipped,omitempty"`
	FreeBeforeBytes uint64               `json:"free_before_bytes,omitempty"`
	FreeAfterBytes  uint64               `json:"free_after_bytes,omitempty"`
	Pruned          []remove.PruneResult `json:"pruned,omitempty"`
	Removed         []remove.Result      `json:"removed,omitempty"`
	Cleaned         []ItemResult         `json:"cleaned,omitempty"`
	FreedKB         int64                `json:"freed_kb"`
	ArtifactAge     string               `json:"artifact_age"`
	TargetFreeBytes uint64               `json:"target_free_bytes,omitempty"`
	TargetMissed    bool                 `json:"target_missed,omitempty"`
	Young           Tally                `json:"kept_young"`
	Busy            Tally                `json:"kept_busy"`
	Errors          []string             `json:"errors,omitempty"`
}

// Tally counts artifacts a sweep left in place for one reason.
type Tally struct {
	Count  int   `json:"count"`
	SizeKB int64 `json:"size_kb"`
}

func (t *Tally) add(kb int64) {
	t.Count++
	t.SizeKB += kb
}

type plan struct {
	now         time.Time
	diskPath    string
	freeFn      func(string) (uint64, error)
	pressure    bool
	freeBefore  uint64
	freeKnown   bool
	goalBytes   uint64 // free space pressure mode cleans toward; 0 = none
	ageFixed    bool   // --artifact-age given: no sliding, no escalation
	runSystem   bool
	sysSkip     string
	artifactAge time.Duration
	systemAge   time.Duration
	simDataAge  time.Duration // system_age, never shortened by disk pressure
	worktreeAge time.Duration
	minSizeKB   int64
	wantPrune   bool
	wantRemove  bool
}

// LoadState reads sweep-state.json from stateDir; a missing file returns zero State.
func LoadState(stateDir string) State {
	var st State
	if stateDir == "" {
		return st
	}
	b, err := os.ReadFile(filepath.Join(stateDir, "sweep-state.json"))
	if err != nil {
		return st
	}
	_ = json.Unmarshal(b, &st)
	return st
}

func saveState(stateDir string, st State) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(stateDir, "sweep-state.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(stateDir, "sweep-state.json"))
}

// Run executes one safe housekeeping sweep.
func Run(ctx context.Context, opts Options) (Report, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	start := time.Now()
	rep := Report{StartedAt: now, DryRun: opts.DryRun}

	if !opts.DryRun && opts.StateDir != "" {
		lock, err := clean.TryLock(filepath.Join(opts.StateDir, "sweep.lock"))
		if errors.Is(err, clean.ErrAlreadyLocked) {
			rep.SkippedLocked = true
			rep.DurationMs = time.Since(start).Milliseconds()
			return rep, nil
		}
		if err != nil {
			return rep, fmt.Errorf("acquire sweep lock: %w", err)
		}
		defer lock.Release()
	}

	state := LoadState(opts.StateDir)
	pl := buildPlan(opts, state, now)
	rep.FreeBeforeBytes = pl.freeBefore
	rep.Pressure = pl.pressure
	rep.ArtifactAge = FormatAge(pl.artifactAge)
	rep.TargetFreeBytes = pl.goalBytes
	rep.SystemRan = pl.runSystem
	rep.SystemSkipped = pl.sysSkip

	found, err := discover.Walk(opts.Roots, discover.Options{MaxDepth: opts.Config.MaxDepth, Skip: opts.Config.Skip})
	if err != nil {
		return rep, err
	}

	sweepWorktrees(ctx, opts, pl, found, &rep)
	sweepArtifacts(ctx, opts, pl, found, &rep)

	switch free, err := pl.freeFn(pl.diskPath); {
	case opts.DryRun && pl.freeKnown:
		rep.FreeAfterBytes = pl.freeBefore + uint64(rep.FreedKB)*1024
	case err == nil:
		rep.FreeAfterBytes = free
	}
	rep.DurationMs = time.Since(start).Milliseconds()

	if !opts.DryRun && opts.StateDir != "" {
		persistState(opts.StateDir, state, rep, pl)
	}
	return rep, nil
}

// NeedsRun is the cheap check behind `sweep --if-needed`: one state-file
// read and one statfs. A full sweep is due when free space is below the
// disk-pressure threshold or the last full sweep is older than
// sweep.full_interval.
func NeedsRun(opts Options) bool {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	last := LoadState(opts.StateDir).LastRun
	interval, err := config.ParseAge(opts.Config.Sweep.FullInterval)
	if err != nil || last.IsZero() || now.Sub(last) >= interval {
		return true
	}
	free, err := freeFn(opts)(diskPath(opts))
	if err != nil {
		return true
	}
	low := lowDiskGB(opts)
	return low > 0 && free < gib(low)
}

func diskPath(opts Options) string {
	if len(opts.Roots) > 0 {
		return opts.Roots[0]
	}
	return "/"
}

func freeFn(opts Options) func(string) (uint64, error) {
	if opts.FreeBytesFn != nil {
		return opts.FreeBytesFn
	}
	return clean.FreeBytes
}

func lowDiskGB(opts Options) int {
	if opts.LowDiskGB != nil {
		return *opts.LowDiskGB
	}
	if opts.Config.Sweep.LowDiskGB != nil {
		return *opts.Config.Sweep.LowDiskGB
	}
	return config.DefaultSweepLowDiskGB
}

func gib(n int) uint64 { return uint64(n) << 30 }

func buildPlan(opts Options, state State, now time.Time) plan {
	sc := opts.Config.Sweep
	pl := plan{
		now:        now,
		diskPath:   diskPath(opts),
		freeFn:     freeFn(opts),
		wantPrune:  sc.Prune == nil || *sc.Prune,
		wantRemove: sc.RemoveSafe,
	}
	if opts.RemoveSafe != nil {
		pl.wantRemove = *opts.RemoveSafe
	}

	lowGB := lowDiskGB(opts)
	if free, err := pl.freeFn(pl.diskPath); err == nil {
		pl.freeBefore, pl.freeKnown = free, true
		pl.pressure = lowGB > 0 && free < gib(lowGB)
	}

	pl.artifactAge, _ = config.ParseAge(sc.ArtifactAge)
	pl.systemAge, _ = config.ParseAge(sc.SystemAge)
	pl.simDataAge = pl.systemAge
	pl.worktreeAge, _ = config.ParseAge(sc.WorktreeAge)
	sysCooldown, _ := config.ParseAge(sc.SystemCooldown)
	pressureAge, err := config.ParseAge(sc.PressureArtifactAge)
	if err != nil {
		pressureAge = pl.artifactAge
	}
	switch {
	case pl.pressure:
		pl.artifactAge = pressureAge
		if d, err := config.ParseAge(sc.PressureSystemAge); err == nil {
			pl.systemAge = d
		}
		targetGB := config.DefaultSweepTargetFreeGB
		if sc.TargetFreeGB != nil {
			targetGB = *sc.TargetFreeGB
		}
		if opts.TargetFreeGB != nil {
			targetGB = *opts.TargetFreeGB
		}
		if targetGB > 0 {
			pl.goalBytes = gib(max(targetGB, lowGB))
		}
	case pl.freeKnown:
		relaxedGB := config.DefaultSweepRelaxedFreeGB
		if sc.RelaxedFreeGB != nil {
			relaxedGB = *sc.RelaxedFreeGB
		}
		pl.artifactAge = slidingAge(pl.freeBefore, gib(lowGB), gib(relaxedGB), pressureAge, pl.artifactAge)
	}
	if opts.ArtifactAge != nil {
		pl.artifactAge = *opts.ArtifactAge
		pl.ageFixed = true
	}

	minSizeMB := config.DefaultSweepMinSizeMB
	if sc.MinSizeMB != nil {
		minSizeMB = *sc.MinSizeMB
	}
	pl.minSizeKB = int64(minSizeMB) * 1024

	if sc.System != nil && *sc.System {
		// Under pressure the schedule runs a full sweep every few minutes;
		// global caches are still cleaned at most once per full_interval, or
		// each run would wipe caches the builds in between just refilled.
		if pl.pressure {
			if d, err := config.ParseAge(sc.FullInterval); err == nil {
				sysCooldown = min(sysCooldown, d)
			}
		}
		switch {
		case opts.ForceSystem || sysCooldown == 0 || state.LastSystemClean.IsZero():
			pl.runSystem = true
		case now.Sub(state.LastSystemClean) >= sysCooldown:
			pl.runSystem = true
		default:
			remaining := (sysCooldown - now.Sub(state.LastSystemClean)).Round(time.Minute)
			pl.sysSkip = fmt.Sprintf("cooldown (%s remaining)", remaining)
		}
	}
	return pl
}

// slidingAge interpolates the artifact idle age linearly with free space:
// lowAge at or below low, highAge at or above high.
func slidingAge(free, low, high uint64, lowAge, highAge time.Duration) time.Duration {
	switch {
	case free >= high:
		return highAge
	case free <= low:
		return lowAge
	}
	frac := float64(free-low) / float64(high-low)
	return (lowAge + time.Duration(frac*float64(highAge-lowAge))).Round(time.Minute)
}

// FormatAge prints a duration without trailing zero units (24h, 3h20m, 10m).
func FormatAge(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func sweepWorktrees(ctx context.Context, opts Options, pl plan, found discover.Result, rep *Report) {
	if !pl.wantPrune && !pl.wantRemove {
		return
	}
	cfg := opts.Config
	scanReport := scan.Run(ctx, found, scan.Options{
		Protect:     cfg.ProtectBranches,
		IgnoreDirty: cfg.IgnoreDirty,
		PatchLimit:  cfg.PatchLimit,
		PRs:         opts.PRs,
		Busy:        opts.Busy,
	})
	if pl.wantPrune {
		rep.Pruned = remove.Prune(ctx, scanReport.Repos, opts.DryRun)
		for _, pr := range rep.Pruned {
			if pr.Error != "" {
				rep.Errors = append(rep.Errors, fmt.Sprintf("prune %s: %s", pr.Repo, pr.Error))
			}
		}
	}
	if !pl.wantRemove {
		return
	}
	var toRemove []scan.Worktree
	for _, w := range scanReport.All() {
		if w.Primary || w.Verdict != scan.Safe {
			continue
		}
		if pl.worktreeAge > 0 && (w.LastActive.IsZero() || pl.now.Sub(w.LastActive) < pl.worktreeAge) {
			continue
		}
		toRemove = append(toRemove, w)
	}
	if len(toRemove) == 0 {
		return
	}
	rep.Removed = remove.Worktrees(ctx, toRemove, remove.Options{
		DeleteBranch: cfg.Sweep.DeleteBranch,
		DryRun:       opts.DryRun,
		IgnoreDirty:  cfg.IgnoreDirty,
	})
	for _, rr := range rep.Removed {
		if rr.Status == remove.Failed {
			rep.Errors = append(rep.Errors, fmt.Sprintf("remove %s: %s", rr.Path, rr.Error))
		}
	}
}

func sweepArtifacts(ctx context.Context, opts Options, pl plan, found discover.Result, rep *Report) {
	cfg := opts.Config
	skipKinds := map[clean.Kind]bool{}
	for _, k := range cfg.Clean.SkipKinds {
		skipKinds[clean.Kind(k)] = true
	}
	findOpts := clean.FindOptions{
		Roots:           opts.Roots,
		MaxDepth:        cfg.MaxDepth,
		Skip:            cfg.Skip,
		Worktrees:       listCleanWorktrees(ctx, found),
		SkipKinds:       skipKinds,
		IncludeSys:      pl.runSystem,
		OlderThan:       pl.systemAge,
		Busy:            opts.Busy,
		PackageInstalls: opts.PackageInstalls,
		Now:             pl.now,
	}
	if len(cfg.Clean.Kinds) > 0 {
		allow := map[clean.Kind]bool{}
		for _, raw := range cfg.Clean.Kinds {
			k := clean.Kind(raw)
			if clean.IsSystemKind(k) && !pl.runSystem {
				continue
			}
			allow[k] = true
		}
		findOpts.Kinds = allow
	}

	var idle []clean.Target
	for _, t := range clean.Find(ctx, findOpts) {
		switch {
		case t.Blocked != "":
			rep.Busy.add(t.SizeKB)
			rep.Cleaned = append(rep.Cleaned, skippedItem(t, t.Blocked))
		case t.SizeKB < pl.minSizeKB:
		case len(t.Busy) > 0:
			rep.Busy.add(t.SizeKB)
			if pl.goalBytes > 0 || t.Eligible(0, effectiveAgeLimit(t, pl), pl.now) {
				rep.Cleaned = append(rep.Cleaned, skippedItem(t, formatBusy(t.Busy[0])))
			}
		default:
			idle = append(idle, t)
		}
	}

	cleaned := make([]bool, len(idle))
	free := pl.freeBefore
	for ti, tier := range tiers(pl) {
		for i, t := range idle {
			if cleaned[i] {
				continue
			}
			if pl.goalBytes > 0 && free >= pl.goalBytes {
				break
			}
			limit, ok := tierLimit(t, pl, ti, tier)
			if !ok || !t.Eligible(0, limit, pl.now) {
				continue
			}
			cleaned[i] = true
			ir := runOneTarget(ctx, t, limit, opts.DryRun)
			rep.Cleaned = append(rep.Cleaned, ir)
			switch ir.Status {
			case StatusFailed:
				rep.Errors = append(rep.Errors, fmt.Sprintf("clean %s (%s): %s", t.Kind, t.TargetDir, ir.Error))
				continue
			case StatusCleaned, StatusWouldClean:
				rep.FreedKB += ir.FreedKB
			}
			free = freeAfter(pl, free, ir, opts.DryRun)
		}
	}
	rep.TargetMissed = pl.goalBytes > 0 && free < pl.goalBytes
	if pl.goalBytes > 0 && !rep.TargetMissed {
		return
	}
	for i, t := range idle {
		if !cleaned[i] {
			rep.Young.add(t.SizeKB)
		}
	}
}

// pressureTiers are the idle ages disk-pressure mode escalates through after
// pressure_artifact_age while free space is still below the target.
var pressureTiers = []time.Duration{10 * time.Minute, 0}

// tiers lists the artifact idle ages to clean at, in order. Normal mode and
// an explicit --artifact-age clean once at the plan's age; pressure mode
// with a free-space target escalates.
func tiers(pl plan) []time.Duration {
	if pl.goalBytes == 0 || pl.ageFixed {
		return []time.Duration{pl.artifactAge}
	}
	return append([]time.Duration{pl.artifactAge}, pressureTiers...)
}

// tierLimit returns the idle age t must reach in tier ti, whose artifact age
// is tier. Age-managed caches (kache, brew, nix, simulator runtimes) and
// simulator device data take their own age and are cleaned in the first
// tier only.
func tierLimit(t clean.Target, pl plan, ti int, tier time.Duration) (time.Duration, bool) {
	base := effectiveAgeLimit(t, pl)
	if ti == 0 {
		return base, true
	}
	if t.AgeManaged || t.Kind == clean.KindSimData {
		return 0, false
	}
	return min(base, tier), true
}

// freeAfter re-reads free space after a clean; a dry run adds the size it
// would have freed instead.
func freeAfter(pl plan, free uint64, ir ItemResult, dryRun bool) uint64 {
	estimate := free + uint64(max(ir.FreedKB, 0))*1024
	if dryRun {
		return estimate
	}
	if now, err := pl.freeFn(pl.diskPath); err == nil {
		return now
	}
	return estimate
}

func skippedItem(t clean.Target, reason string) ItemResult {
	return ItemResult{
		Kind:      t.Kind,
		Scope:     t.Scope,
		Dir:       t.Dir,
		TargetDir: t.TargetDir,
		SizeKB:    t.SizeKB,
		Status:    StatusSkipped,
		Error:     reason,
	}
}

func effectiveAgeLimit(t clean.Target, pl plan) time.Duration {
	if t.Scope != clean.ScopeSystem {
		return pl.artifactAge
	}
	if t.Kind == clean.KindSimData {
		return pl.simDataAge
	}
	// Under disk pressure, allow non-age-managed system caches (go, npm)
	// to be cleared even if recently used.
	if pl.pressure && (t.Kind == clean.KindGo || t.Kind == clean.KindNPM) {
		return 0
	}
	return pl.systemAge
}

func runOneTarget(ctx context.Context, t clean.Target, ageLimit time.Duration, dryRun bool) ItemResult {
	ir := ItemResult{
		Kind:      t.Kind,
		Scope:     t.Scope,
		Dir:       t.Dir,
		TargetDir: t.TargetDir,
		SizeKB:    t.SizeKB,
	}
	switch {
	case dryRun:
		ir.Status = StatusWouldClean
		ir.FreedKB = t.SizeKB
	default:
		freed, err := clean.Run(ctx, t, clean.CleanOptions{OlderThan: ageLimit})
		if err != nil {
			ir.Status = StatusFailed
			ir.Error = err.Error()
		} else {
			ir.Status = StatusCleaned
			ir.FreedKB = freed
		}
	}
	return ir
}

func persistState(stateDir string, prev State, rep Report, pl plan) {
	next := prev
	next.LastRun = pl.now
	if pl.runSystem {
		next.LastSystemClean = pl.now
	}
	next.LastPressure = rep.Pressure
	next.LastFreedKB = rep.FreedKB
	next.LastFreeBefore = rep.FreeBeforeBytes
	next.LastFreeAfter = rep.FreeAfterBytes
	next.LastPruned = countPruned(rep.Pruned)
	next.LastRemoved = countRemoved(rep.Removed)
	next.LastCleaned = countCleaned(rep.Cleaned)
	if next.LastCleaned > 0 || next.LastRemoved > 0 {
		next.LastCleanRun = pl.now
		next.LastCleanFreedKB = rep.FreedKB
		next.LastCleanCount = next.LastCleaned + next.LastRemoved
	}
	if rep.Pressure {
		next.LastPressureRun = pl.now
		next.LastPressureMissed = rep.TargetMissed
		next.LastPressureFreeAfter = rep.FreeAfterBytes
		next.LastPressureTarget = rep.TargetFreeBytes
	}
	next.History = appendHistory(prev.History, RunRecord{
		At:           pl.now,
		FreedKB:      rep.FreedKB,
		Cleaned:      next.LastCleaned + next.LastRemoved,
		Pressure:     rep.Pressure,
		TargetMissed: rep.TargetMissed,
	})
	_ = saveState(stateDir, next)
}

func appendHistory(prev []RunRecord, r RunRecord) []RunRecord {
	out := make([]RunRecord, 0, min(len(prev)+1, historyMax))
	for _, h := range prev {
		if r.At.Sub(h.At) <= historyWindow {
			out = append(out, h)
		}
	}
	out = append(out, r)
	if len(out) > historyMax {
		out = out[len(out)-historyMax:]
	}
	return out
}

func listCleanWorktrees(ctx context.Context, found discover.Result) []clean.Worktree {
	var out []clean.Worktree
	for _, r := range found.Repos {
		list, err := gitx.ListWorktrees(ctx, r.Dir)
		if err != nil {
			continue
		}
		name := filepath.Base(r.Dir)
		for _, w := range list {
			if !w.Bare && !w.Prunable {
				out = append(out, clean.Worktree{Repo: name, Path: w.Path})
			}
		}
	}
	return out
}

func formatBusy(p scan.Proc) string {
	if p.PID > 0 {
		return fmt.Sprintf("in use by %s (pid %d)", p.Command, p.PID)
	}
	return fmt.Sprintf("in use by %s", p.Command)
}

func countPruned(ps []remove.PruneResult) int {
	n := 0
	for _, p := range ps {
		if p.Error == "" {
			n += len(p.Entries)
		}
	}
	return n
}

func countRemoved(rs []remove.Result) int {
	n := 0
	for _, r := range rs {
		if r.Status == remove.Removed {
			n++
		}
	}
	return n
}

func countCleaned(cs []ItemResult) int {
	n := 0
	for _, c := range cs {
		if c.Status == StatusCleaned {
			n++
		}
	}
	return n
}
