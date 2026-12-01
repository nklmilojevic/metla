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
	Busy        func(string) []scan.Proc
	PRs         func(ctx context.Context, repoDir, branch string) *scan.PR
	FreeBytesFn func(string) (uint64, error)
	Now         time.Time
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
	Errors          []string             `json:"errors,omitempty"`
}

type plan struct {
	now         time.Time
	diskPath    string
	freeFn      func(string) (uint64, error)
	pressure    bool
	runSystem   bool
	sysSkip     string
	artifactAge time.Duration
	systemAge   time.Duration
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
	pl, freeBefore := buildPlan(opts, state, now)
	rep.FreeBeforeBytes = freeBefore
	rep.Pressure = pl.pressure
	rep.SystemRan = pl.runSystem
	rep.SystemSkipped = pl.sysSkip

	found, err := discover.Walk(opts.Roots, discover.Options{MaxDepth: opts.Config.MaxDepth, Skip: opts.Config.Skip})
	if err != nil {
		return rep, err
	}

	sweepWorktrees(ctx, opts, pl, found, &rep)
	sweepArtifacts(ctx, opts, pl, found, &rep)

	if free, err := pl.freeFn(pl.diskPath); err == nil {
		rep.FreeAfterBytes = free
	}
	rep.DurationMs = time.Since(start).Milliseconds()

	if !opts.DryRun && opts.StateDir != "" {
		persistState(opts.StateDir, state, rep, pl)
	}
	return rep, nil
}

func buildPlan(opts Options, state State, now time.Time) (plan, uint64) {
	sc := opts.Config.Sweep
	pl := plan{
		now:        now,
		diskPath:   "/",
		freeFn:     opts.FreeBytesFn,
		wantPrune:  sc.Prune == nil || *sc.Prune,
		wantRemove: sc.RemoveSafe,
	}
	if len(opts.Roots) > 0 {
		pl.diskPath = opts.Roots[0]
	}
	if pl.freeFn == nil {
		pl.freeFn = clean.FreeBytes
	}
	if opts.RemoveSafe != nil {
		pl.wantRemove = *opts.RemoveSafe
	}

	var freeBefore uint64
	if free, err := pl.freeFn(pl.diskPath); err == nil {
		freeBefore = free
		lowGB := config.DefaultSweepLowDiskGB
		if sc.LowDiskGB != nil {
			lowGB = *sc.LowDiskGB
		}
		if opts.LowDiskGB != nil {
			lowGB = *opts.LowDiskGB
		}
		if lowGB > 0 && free < uint64(lowGB)*(1<<30) {
			pl.pressure = true
		}
	}

	pl.artifactAge, _ = config.ParseAge(sc.ArtifactAge)
	pl.systemAge, _ = config.ParseAge(sc.SystemAge)
	pl.worktreeAge, _ = config.ParseAge(sc.WorktreeAge)
	sysCooldown, _ := config.ParseAge(sc.SystemCooldown)
	if pl.pressure {
		if d, err := config.ParseAge(sc.PressureArtifactAge); err == nil {
			pl.artifactAge = d
		}
		if d, err := config.ParseAge(sc.PressureSystemAge); err == nil {
			pl.systemAge = d
		}
	}
	if opts.ArtifactAge != nil {
		pl.artifactAge = *opts.ArtifactAge
	}

	minSizeMB := config.DefaultSweepMinSizeMB
	if sc.MinSizeMB != nil {
		minSizeMB = *sc.MinSizeMB
	}
	pl.minSizeKB = int64(minSizeMB) * 1024

	if sc.System != nil && *sc.System {
		switch {
		case opts.ForceSystem || pl.pressure || sysCooldown == 0 || state.LastSystemClean.IsZero():
			pl.runSystem = true
		case now.Sub(state.LastSystemClean) >= sysCooldown:
			pl.runSystem = true
		default:
			remaining := (sysCooldown - now.Sub(state.LastSystemClean)).Round(time.Minute)
			pl.sysSkip = fmt.Sprintf("cooldown (%s remaining)", remaining)
		}
	}
	return pl, freeBefore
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
		Roots:      opts.Roots,
		MaxDepth:   cfg.MaxDepth,
		Skip:       cfg.Skip,
		Worktrees:  listCleanWorktrees(ctx, found),
		SkipKinds:  skipKinds,
		IncludeSys: pl.runSystem,
		OlderThan:  pl.systemAge,
		Busy:       opts.Busy,
		Now:        pl.now,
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

	for _, t := range clean.Find(ctx, findOpts) {
		ageLimit := effectiveAgeLimit(t, pl)
		if !t.Eligible(pl.minSizeKB, ageLimit, pl.now) {
			continue
		}
		ir := runOneTarget(ctx, t, ageLimit, opts.DryRun)
		if ir.Status == StatusCleaned || ir.Status == StatusWouldClean {
			rep.FreedKB += ir.FreedKB
		}
		if ir.Status == StatusFailed {
			rep.Errors = append(rep.Errors, fmt.Sprintf("clean %s (%s): %s", t.Kind, t.TargetDir, ir.Error))
		}
		rep.Cleaned = append(rep.Cleaned, ir)
	}
}

func effectiveAgeLimit(t clean.Target, pl plan) time.Duration {
	if t.Scope != clean.ScopeSystem {
		return pl.artifactAge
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
	case len(t.Busy) > 0:
		ir.Status = StatusSkipped
		ir.Error = formatBusy(t.Busy[0])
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
	_ = saveState(stateDir, next)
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
