package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nklmilojevic/metla/internal/clean"
	"github.com/nklmilojevic/metla/internal/config"
	"github.com/nklmilojevic/metla/internal/gh"
	"github.com/nklmilojevic/metla/internal/remove"
	"github.com/nklmilojevic/metla/internal/style"
	"github.com/nklmilojevic/metla/internal/sweep"
)

func newSweepCmd(a *app) *cobra.Command {
	var dryRun, yes, asJSON, forceSystem, removeSafe, ifNeeded bool
	var artifactAge string
	var lowDiskGB, targetFreeGB int
	cmd := &cobra.Command{
		Use:   "sweep [path...]",
		Short: "Run one safe housekeeping pass (for periodic launchd/systemd schedules)",
		Long: `sweep runs a single unattended housekeeping pass designed for launchd or
systemd timers:

  1. With --if-needed, exits at once unless free space is below
     sweep.low_disk_gb or the last full sweep is older than
     sweep.full_interval (default 1h). The check is one statfs and one
     state-file read, so a timer can run it every few minutes.
  2. Acquires a non-blocking lock so overlapping runs exit cleanly.
  3. Picks the artifact idle age from free space: sweep.artifact_age
     (default 24h) at or above sweep.relaxed_free_gb (default 120 GB),
     sliding linearly down to sweep.pressure_artifact_age (default 1h) at
     sweep.low_disk_gb (default 40 GB).
  4. Below sweep.low_disk_gb, enters disk-pressure mode: the system cooldown
     shrinks to sweep.full_interval, and cleaning works toward
     sweep.target_free_gb (default 80 GB), largest first, escalating from
     pressure_artifact_age to 10 minutes to any idle artifact, and stopping
     once the target is reached.
  5. Prunes stale git worktree records (and optionally removes old safe
     worktrees when sweep.remove_safe is enabled or --worktrees is passed).
  6. Cleans idle project build artifacts (Cargo, Swift, Xcode, Node, Zig,
     Python) and, on cooldown or disk pressure, global developer caches
     (kache, Go, Homebrew, Nix, superseded simulators, shut-down simulator
     device data, Xcode DerivedData, npm).

Active builds, locked build directories, and booted simulators are always
skipped.`,
		Example: `  metla sweep --dry-run
  metla sweep --yes --if-needed
  metla sweep --dry-run --low-disk-gb 1000 --target-free-gb 1000
  metla sweep --force-system --dry-run`,
		RunE: func(cmd *cobra.Command, args []string) error {
			stateDir, err := config.StateDir()
			if err != nil {
				return err
			}
			opts := sweep.Options{
				Roots:       a.roots(args),
				Config:      a.cfg,
				StateDir:    stateDir,
				DryRun:      dryRun,
				ForceSystem: forceSystem,
			}
			if cmd.Flags().Changed("low-disk-gb") {
				if lowDiskGB < 0 {
					return usageErr("--low-disk-gb must not be negative")
				}
				opts.LowDiskGB = &lowDiskGB
			}
			if ifNeeded && !sweep.NeedsRun(opts) {
				return nil
			}
			if !dryRun && !yes {
				if !a.tty(a.stderr) || a.stdin == nil {
					return refusedErr("not a terminal; pass --yes to sweep without confirmation, or --dry-run")
				}
				say(a.stderr, "Run housekeeping sweep now? [y/N] ")
				if err := a.readYes(); err != nil {
					return err
				}
			}

			opts.Busy, opts.PackageInstalls = a.cleanBusy()
			if cmd.Flags().Changed("worktrees") {
				opts.RemoveSafe = &removeSafe
			}
			if cmd.Flags().Changed("target-free-gb") {
				if targetFreeGB < 0 {
					return usageErr("--target-free-gb must not be negative")
				}
				opts.TargetFreeGB = &targetFreeGB
			}
			if artifactAge != "" {
				d, err := parseAge(artifactAge)
				if err != nil {
					return usageErr("--artifact-age: %v", err)
				}
				opts.ArtifactAge = &d
			}
			if a.cfg.PRs {
				opts.PRs = a.prFn
				if opts.PRs == nil && gh.Available() {
					opts.PRs = gh.Lookup
				}
			}

			rep, err := sweep.Run(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if asJSON {
				if err := writeJSON(a.stdout, rep); err != nil {
					return err
				}
			} else {
				a.printSweep(rep)
			}
			if len(rep.Errors) > 0 {
				return &ExitError{Code: ExitFailed, Err: fmt.Errorf("%d sweep actions failed", len(rep.Errors))}
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.BoolVarP(&dryRun, "dry-run", "n", false, "show what sweep would do without changing anything")
	fl.BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	fl.BoolVar(&asJSON, "json", false, "print the sweep report as JSON")
	fl.BoolVar(&forceSystem, "force-system", false, "ignore system_cooldown and inspect global caches now")
	fl.BoolVar(&removeSafe, "worktrees", false, "also remove old safe worktrees (overrides sweep.remove_safe)")
	fl.StringVar(&artifactAge, "artifact-age", "", "override minimum idle age for project build artifacts, e.g. 2h or 24h")
	fl.IntVar(&lowDiskGB, "low-disk-gb", 0, "override disk-pressure threshold in GB (default from config, 40)")
	fl.IntVar(&targetFreeGB, "target-free-gb", 0, "free-space goal of disk-pressure mode in GB, 0 disables (default from config, 80)")
	fl.BoolVar(&ifNeeded, "if-needed", false, "exit quietly unless disk space is low or the last full sweep is older than sweep.full_interval")
	cmd.ValidArgsFunction = completeDirs
	_ = cmd.RegisterFlagCompletionFunc("artifact-age", completeAges)
	_ = cmd.RegisterFlagCompletionFunc("low-disk-gb", noFiles)
	_ = cmd.RegisterFlagCompletionFunc("target-free-gb", noFiles)
	return cmd
}

func (a *app) printSweep(rep sweep.Report) {
	ts := rep.StartedAt.Format(time.RFC3339)
	if rep.SkippedLocked {
		sayf(a.stdout, "%s sweep skipped: another sweep is already running\n", ts)
		return
	}
	mode := "normal"
	if rep.Pressure {
		mode = "disk-pressure"
	}
	if rep.DryRun {
		mode += ", dry-run"
	}
	diskNote := ""
	if rep.FreeBeforeBytes > 0 {
		diskNote = fmt.Sprintf(" free=%s->%s", humanBytes(rep.FreeBeforeBytes), humanBytes(rep.FreeAfterBytes))
	}
	pruned := 0
	for _, pr := range rep.Pruned {
		if pr.Error == "" {
			pruned += len(pr.Entries)
		}
	}
	removed := 0
	for _, rr := range rep.Removed {
		if rr.Status == remove.Removed || rr.Status == remove.WouldRemove {
			removed++
		}
	}
	cleaned, skipped, failed := 0, 0, 0
	for _, c := range rep.Cleaned {
		switch c.Status {
		case sweep.StatusCleaned, sweep.StatusWouldClean:
			cleaned++
		case sweep.StatusSkipped:
			skipped++
		case sweep.StatusFailed:
			failed++
		}
	}

	sayf(a.stdout, "%s sweep (%s): age=%s pruned=%d removed=%d cleaned=%d skipped=%d failed=%d freed~%s%s in %dms\n",
		ts, mode, rep.ArtifactAge, pruned, removed, cleaned, skipped, failed, humanKB(rep.FreedKB), diskNote, rep.DurationMs)
	if rep.SystemSkipped != "" {
		sayf(a.stdout, "  system caches: skipped (%s)\n", rep.SystemSkipped)
	}
	if cleaned == 0 && removed == 0 {
		sayf(a.stdout, "  nothing cleaned: %d %s (%s) idle less than %s, %d %s (%s) busy\n",
			rep.Young.Count, style.Plural(rep.Young.Count, "artifact", "artifacts"), humanKB(rep.Young.SizeKB), rep.ArtifactAge,
			rep.Busy.Count, style.Plural(rep.Busy.Count, "artifact", "artifacts"), humanKB(rep.Busy.SizeKB))
	}
	if rep.TargetMissed {
		sayf(a.stdout, "  free-space target not met: %s free, target %s, %s left untouched because it was busy\n",
			humanBytes(rep.FreeAfterBytes), humanBytes(rep.TargetFreeBytes), humanKB(rep.Busy.SizeKB))
	}
	for _, c := range rep.Cleaned {
		note := ""
		if c.Error != "" {
			note = " (" + c.Error + ")"
		}
		kb := c.FreedKB
		if kb == 0 {
			kb = c.SizeKB
		}
		target := tilde(c.TargetDir)
		if c.Kind == clean.KindSimulator || c.Kind == clean.KindSimData {
			target = c.Dir
		}
		sayf(a.stdout, "  %-11s %-14s %6s  %s%s\n", c.Status, string(c.Kind), humanKB(kb), target, note)
	}
	for _, e := range rep.Errors {
		sayf(a.stderr, "  error: %s\n", strings.TrimSpace(e))
	}
}

func humanBytes(b uint64) string {
	return humanKB(int64(b / 1024))
}
