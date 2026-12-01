package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nklmilojevic/metla/internal/config"
	"github.com/nklmilojevic/metla/internal/gh"
	"github.com/nklmilojevic/metla/internal/remove"
	"github.com/nklmilojevic/metla/internal/sweep"
)

func newSweepCmd(a *app) *cobra.Command {
	var dryRun, yes, asJSON, forceSystem, removeSafe bool
	var artifactAge string
	var lowDiskGB int
	cmd := &cobra.Command{
		Use:   "sweep [path...]",
		Short: "Run one safe housekeeping pass (for periodic launchd/systemd schedules)",
		Long: `sweep runs a single unattended housekeeping pass designed for hourly
launchd or systemd timers:

  1. Acquires a non-blocking lock so overlapping runs exit cleanly.
  2. Checks available disk space; below sweep.low_disk_gb (default 40 GB),
     enters disk-pressure mode with shorter idle ages and no system cooldown.
  3. Prunes stale git worktree records (and optionally removes old safe
     worktrees when sweep.remove_safe is enabled or --worktrees is passed).
  4. Cleans idle project build artifacts (Cargo, Swift, Xcode, Node, Zig,
     Python) and, on cooldown or disk pressure, global developer caches
     (kache, Go, Homebrew, Nix, superseded simulators, Xcode DerivedData, npm).

Active builds, locked directories, and in-use workspaces are always skipped.`,
		Example: `  metla sweep --dry-run
  metla sweep --yes
  metla sweep --force-system --dry-run`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !dryRun && !yes {
				if !a.tty(a.stderr) || a.stdin == nil {
					return refusedErr("not a terminal; pass --yes to sweep without confirmation, or --dry-run")
				}
				say(a.stderr, "Run housekeeping sweep now? [y/N] ")
				if err := a.readYes(); err != nil {
					return err
				}
			}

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
				Busy:        a.cleanBusyFn(),
			}
			if cmd.Flags().Changed("worktrees") {
				opts.RemoveSafe = &removeSafe
			}
			if cmd.Flags().Changed("low-disk-gb") {
				if lowDiskGB < 0 {
					return usageErr("--low-disk-gb must not be negative")
				}
				opts.LowDiskGB = &lowDiskGB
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
	cmd.ValidArgsFunction = completeDirs
	_ = cmd.RegisterFlagCompletionFunc("artifact-age", completeAges)
	_ = cmd.RegisterFlagCompletionFunc("low-disk-gb", noFiles)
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

	sayf(a.stdout, "%s sweep (%s): pruned=%d removed=%d cleaned=%d skipped=%d failed=%d freed~%s%s in %dms\n",
		ts, mode, pruned, removed, cleaned, skipped, failed, humanKB(rep.FreedKB), diskNote, rep.DurationMs)
	if rep.SystemSkipped != "" {
		sayf(a.stdout, "  system caches: skipped (%s)\n", rep.SystemSkipped)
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
		sayf(a.stdout, "  %-11s %-13s %6s  %s%s\n", c.Status, string(c.Kind), humanKB(kb), tilde(c.TargetDir), note)
	}
	for _, e := range rep.Errors {
		sayf(a.stderr, "  error: %s\n", strings.TrimSpace(e))
	}
}

func humanBytes(b uint64) string {
	return humanKB(int64(b / 1024))
}
