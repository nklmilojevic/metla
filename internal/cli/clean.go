package cli

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/nklmilojevic/metla/internal/busy"
	"github.com/nklmilojevic/metla/internal/clean"
	"github.com/nklmilojevic/metla/internal/config"
	"github.com/nklmilojevic/metla/internal/discover"
	"github.com/nklmilojevic/metla/internal/gitx"
	"github.com/nklmilojevic/metla/internal/scan"
	"github.com/nklmilojevic/metla/internal/style"
)

// Statuses a clean result can have.
const (
	statusCleaned    = "cleaned"
	statusWouldClean = "would-clean"
	statusSkipped    = "skipped"
	statusFailed     = "failed"
)

// cleanResult is what happened to one artifact directory or developer cache.
type cleanResult struct {
	clean.Target
	FreedKB int64  `json:"freed_kb,omitempty"`
	Status  string `json:"status"` // cleaned, would-clean, skipped or failed
	Error   string `json:"error,omitempty"`
}

type cleanFlags struct {
	depth     int
	minSizeMB int
	olderThan string
	only      []string
	skip      []string
	all       bool
	system    bool
	dryRun    bool
	yes       bool
	force     bool
	asJSON    bool
}

func newCleanCmd(a *app) *cobra.Command {
	f := &cleanFlags{}
	cmd := &cobra.Command{
		Use:   "clean [path...]",
		Short: "Clean stale build artifacts and developer caches",
		Long: `clean finds rebuildable build artifacts (Rust target/ and standalone
CARGO_TARGET_DIRs including hidden .target-* dirs, SwiftPM .build*, Xcode
DerivedData, JS/TS framework caches, Zig and Python caches) under the given
paths (default: the configured roots) and frees them.

Pass --all (-a) to also include global developer caches (kache, Go build cache,
Homebrew cache, Nix dead store paths, superseded simulator runtimes, data of
shut-down simulator devices, global Xcode DerivedData, and npm cache), or
--system for global caches only. Use --only and --skip to filter by kind.

A build directory is skipped unless --force is given while a process works
inside it, a build tool works in its project or names it in its arguments,
or cargo or SwiftPM holds its lock. Other processes in the project (shells,
editors, agents) do not count. The npm cache is busy only during a package
install. A booted simulator is never erased, even with --force, and a
shut-down one only when it has not been booted for --older-than (7 days
when not given).`,
		Example: `  metla clean --dry-run
  metla clean --all --older-than 7d --dry-run
  metla clean --only cargo,swift,kache,go --yes
  metla clean --system --min-size 50 --yes`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runClean(cmd, args, f)
		},
	}
	fl := cmd.Flags()
	fl.IntVar(&f.depth, "depth", 0, "directory levels to search below each root (default from config, 3)")
	fl.StringVar(&f.olderThan, "older-than", "", "only artifacts untouched for at least this long, e.g. 24h or 14d")
	fl.IntVar(&f.minSizeMB, "min-size", config.DefaultCleanMinSizeMB, "only targets of at least this many MB")
	fl.StringSliceVar(&f.only, "only", nil, "only clean these kinds (repeatable, e.g. cargo,swift,kache,go)")
	fl.StringSliceVar(&f.skip, "skip", nil, "skip these kinds (repeatable, e.g. nix,simulator)")
	fl.BoolVarP(&f.all, "all", "a", false, "include global developer caches in addition to project build artifacts")
	fl.BoolVar(&f.system, "system", false, "clean only global developer caches (skip project build artifacts)")
	fl.BoolVarP(&f.dryRun, "dry-run", "n", false, "show what would be cleaned, change nothing")
	fl.BoolVarP(&f.yes, "yes", "y", false, "do not ask for confirmation")
	fl.BoolVarP(&f.force, "force", "f", false, "also clean targets with an active process or lock")
	fl.BoolVar(&f.asJSON, "json", false, "print results as JSON")
	cmd.ValidArgsFunction = completeDirs
	_ = cmd.RegisterFlagCompletionFunc("depth", noFiles)
	_ = cmd.RegisterFlagCompletionFunc("min-size", noFiles)
	_ = cmd.RegisterFlagCompletionFunc("older-than", completeAges)
	_ = cmd.RegisterFlagCompletionFunc("only", completeCleanKinds)
	_ = cmd.RegisterFlagCompletionFunc("skip", completeCleanKinds)
	return cmd
}

func completeCleanKinds(*cobra.Command, []string, string) ([]cobra.Completion, cobra.ShellCompDirective) {
	out := make([]cobra.Completion, 0, len(clean.AllKinds))
	for _, k := range clean.AllKinds {
		out = append(out, cobra.CompletionWithDesc(string(k), clean.KindHelp[k]))
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

func (a *app) runClean(cmd *cobra.Command, args []string, f *cleanFlags) error {
	ctx := cmd.Context()
	findOpts, minSizeMB, minAge, err := a.buildCleanOptions(cmd, args, f)
	if err != nil {
		return err
	}

	minSizeKB := int64(minSizeMB) * 1024
	var targets []clean.Target
	for _, t := range clean.Find(ctx, findOpts) {
		if t.Blocked == "" && !t.Eligible(minSizeKB, minAge, findOpts.Now) {
			continue
		}
		targets = append(targets, t)
	}
	if len(targets) == 0 {
		if f.asJSON {
			return writeJSON(a.stdout, map[string]any{resultsKey: []cleanResult{}})
		}
		sayln(a.stdout, "No build artifacts or caches to clean.")
		return nil
	}
	if !f.dryRun && !f.yes {
		if err := a.confirmClean(targets, f.force); err != nil {
			return err
		}
	}

	st := a.styles()
	var p *progress
	if !f.dryRun {
		p = a.newProgress("cleaning", len(targets))
	}
	results := executeClean(ctx, targets, minAge, f.dryRun, f.force, f.asJSON, st, p)
	return a.finishClean(results, f.dryRun, f.asJSON, p)
}

func (a *app) buildCleanOptions(cmd *cobra.Command, args []string, f *cleanFlags) (clean.FindOptions, int, time.Duration, error) {
	if f.system && len(args) > 0 {
		return clean.FindOptions{}, 0, 0, usageErr("--system cannot be combined with explicit path arguments")
	}
	if f.system && f.all {
		return clean.FindOptions{}, 0, 0, usageErr("pass --system or --all, not both")
	}
	var minAge time.Duration
	if f.olderThan != "" {
		d, err := parseAge(f.olderThan)
		if err != nil {
			return clean.FindOptions{}, 0, 0, usageErr("--older-than: %v", err)
		}
		minAge = d
	}
	onlyKinds, err := parseCleanKinds(f.only, a.cfg.Clean.Kinds)
	if err != nil {
		return clean.FindOptions{}, 0, 0, err
	}
	skipKinds, err := parseCleanKinds(f.skip, a.cfg.Clean.SkipKinds)
	if err != nil {
		return clean.FindOptions{}, 0, 0, err
	}
	minSizeMB := f.minSizeMB
	if !cmd.Flags().Changed("min-size") && a.cfg.Clean.MinSizeMB != nil {
		minSizeMB = *a.cfg.Clean.MinSizeMB
	}
	if minSizeMB < 0 {
		return clean.FindOptions{}, 0, 0, usageErr("--min-size must not be negative")
	}
	depth := a.cfg.MaxDepth
	if f.depth > 0 {
		depth = f.depth
	}
	includeSys := f.all || (a.cfg.Clean.System && len(args) == 0 && len(f.only) == 0)
	busyFn, installs := a.cleanBusy()
	findOpts := clean.FindOptions{
		MaxDepth:        depth,
		Skip:            a.cfg.Skip,
		Kinds:           onlyKinds,
		SkipKinds:       skipKinds,
		IncludeSys:      includeSys,
		OnlySys:         f.system,
		OlderThan:       minAge,
		Busy:            busyFn,
		PackageInstalls: installs,
		Now:             time.Now(),
	}
	if needsProjectDiscovery(findOpts) {
		roots := a.roots(args)
		found, err := discover.Walk(roots, discover.Options{MaxDepth: depth, Skip: a.cfg.Skip})
		if err != nil {
			return clean.FindOptions{}, 0, 0, err
		}
		findOpts.Roots = roots
		findOpts.Worktrees = worktreesOf(cmd.Context(), found)
	}
	return findOpts, minSizeMB, minAge, nil
}

func (a *app) finishClean(results []cleanResult, dryRun, asJSON bool, p *progress) error {
	failed := false
	for _, r := range results {
		failed = failed || r.Status == statusFailed
	}
	switch {
	case asJSON:
		if err := writeJSON(a.stdout, map[string]any{resultsKey: results}); err != nil {
			return err
		}
	case dryRun:
		a.printClean(results)
	default:
		p.end()
		sayln(a.stdout)
		sayf(a.stdout, "freed about %s in %s\n", humanKB(freedKB(results)), p.elapsed().Round(100*time.Millisecond))
	}
	if failed {
		return &ExitError{Code: ExitFailed, Err: fmt.Errorf("some cleanups failed")}
	}
	return nil
}

// cleanBusy returns the busy probes for artifact cleaning from one process
// table snapshot: who is using a path, and which package installs run.
func (a *app) cleanBusy() (func(string) []scan.Proc, func() []scan.Proc) {
	if a.busyFn != nil {
		return a.busyFn, nil
	}
	t := busy.Snapshot()
	return t.Using, t.PackageInstalls
}

func parseCleanKinds(flagVals, cfgVals []string) (map[clean.Kind]bool, error) {
	raw := flagVals
	if len(raw) == 0 {
		raw = cfgVals
	}
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[clean.Kind]bool, len(raw))
	for _, v := range raw {
		k := clean.Kind(strings.TrimSpace(v))
		if !clean.ValidKind(k) {
			return nil, usageErr("unknown clean kind %q", v)
		}
		out[k] = true
	}
	return out, nil
}

func needsProjectDiscovery(opts clean.FindOptions) bool {
	if opts.OnlySys {
		return false
	}
	if len(opts.Kinds) == 0 {
		return true
	}
	for k := range opts.Kinds {
		if !clean.IsSystemKind(k) && !opts.SkipKinds[k] {
			return true
		}
	}
	return false
}

func executeClean(
	ctx context.Context,
	targets []clean.Target,
	minAge time.Duration,
	dryRun, force, asJSON bool,
	st style.Styles,
	p *progress,
) []cleanResult {
	results := make([]cleanResult, len(targets))
	sem := make(chan struct{}, 4)
	var mu sync.Mutex
	var wg sync.WaitGroup
	finished := 0
	for i, t := range targets {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			r := cleanOne(ctx, t, minAge, dryRun, force)
			mu.Lock()
			defer mu.Unlock()
			results[i] = r
			finished++
			if p != nil {
				line := ""
				if !asJSON {
					line = cleanLine(st, r)
				}
				p.step(finished, line)
			}
		})
	}
	wg.Wait()
	return results
}

func cleanOne(ctx context.Context, t clean.Target, minAge time.Duration, dryRun, force bool) cleanResult {
	r := cleanResult{Target: t, Status: statusCleaned}
	switch {
	case t.Blocked != "":
		r.Status = statusSkipped
		r.Error = t.Blocked
	case len(t.Busy) > 0 && !force:
		r.Status = statusSkipped
		r.Error = busyReason(t.Busy[0]) + "; pass --force"
	case dryRun:
		r.Status = statusWouldClean
		r.FreedKB = t.SizeKB
	default:
		freed, err := clean.Run(ctx, t, clean.CleanOptions{OlderThan: minAge, Force: force})
		if err != nil {
			r.Status, r.Error = statusFailed, err.Error()
		} else {
			r.FreedKB = freed
		}
	}
	return r
}

func busyReason(p scan.Proc) string {
	if p.PID > 0 {
		return fmt.Sprintf("in use by %s (pid %d)", p.Command, p.PID)
	}
	return fmt.Sprintf("in use by %s", p.Command)
}

func cleanLine(st style.Styles, r cleanResult) string {
	kb := r.FreedKB
	if kb == 0 && r.Status != statusCleaned {
		kb = r.SizeKB
	}
	line := fmt.Sprintf("%-8s %-13s %6s  %s", r.Status, string(r.Kind), humanKB(kb), displayTarget(r.Target))
	if r.Error != "" {
		line += st.Muted.Render("  (" + r.Error + ")")
	}
	if r.Status == statusFailed {
		line = st.Err.Render(line)
	}
	return line
}

func displayTarget(t clean.Target) string {
	if t.Kind == clean.KindSimulator || t.Kind == clean.KindSimData {
		return t.Dir
	}
	if t.TargetDir != "" && t.TargetDir != t.Dir {
		return tilde(t.TargetDir)
	}
	return tilde(t.Dir)
}

func freedKB(results []cleanResult) int64 {
	var kb int64
	for _, r := range results {
		switch r.Status {
		case statusCleaned:
			kb += r.FreedKB
		case statusWouldClean:
			kb += r.SizeKB
		}
	}
	return kb
}

// worktreesOf lists every worktree of the repositories, main ones included.
func worktreesOf(ctx context.Context, found discover.Result) []clean.Worktree {
	lists := make([][]clean.Worktree, len(found.Repos))
	sem := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i, r := range found.Repos {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			list, err := gitx.ListWorktrees(ctx, r.Dir)
			if err != nil {
				return
			}
			name := strings.TrimSuffix(lastElem(r.Dir), ".git")
			for _, w := range list {
				if !w.Bare && !w.Prunable {
					lists[i] = append(lists[i], clean.Worktree{Repo: name, Path: w.Path})
				}
			}
		})
	}
	wg.Wait()
	var out []clean.Worktree
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

func lastElem(p string) string {
	if i := strings.LastIndexByte(strings.TrimRight(p, "/"), '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

func (a *app) confirmClean(ts []clean.Target, force bool) error {
	if !a.tty(a.stderr) || a.stdin == nil {
		return refusedErr("not a terminal; pass --yes to clean without confirmation, or --dry-run")
	}
	var n int
	var kb int64
	for _, t := range ts {
		if t.Blocked == "" && (len(t.Busy) == 0 || force) {
			n++
			kb += t.SizeKB
		}
	}
	if n == 0 {
		return nil
	}
	sayf(a.stderr, "Clean %d %s, freeing up to %s? [y/N] ",
		n, style.Plural(n, "target", "targets"), humanKB(kb))
	return a.readYes()
}

func (a *app) printClean(results []cleanResult) {
	st := a.styles()
	rows := make([][]string, 0, 1+len(results))
	rows = append(rows, []string{"STATUS", "KIND", "SIZE", "AGE", "TARGET", ""})
	for _, r := range results {
		age := "-"
		if !r.LastBuilt.IsZero() {
			age = style.Age(r.AgeDays) + " ago"
		}
		note := r.Error
		if note == "" && r.Label != "" && r.Kind != clean.KindSimulator && r.Kind != clean.KindSimData {
			note = r.Label
		}
		rows = append(rows, []string{r.Status, string(r.Kind), humanKB(r.SizeKB), age, displayTarget(r.Target), st.Muted.Render(note)})
	}
	writeTable(a.stdout, rows, st)
	sayln(a.stdout)
	sayf(a.stdout, "would free up to %s\n", humanKB(freedKB(results)))
}
