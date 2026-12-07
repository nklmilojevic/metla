package cli

import (
	"fmt"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/nklmilojevic/metla/internal/config"
	"github.com/nklmilojevic/metla/internal/schedule"
	"github.com/nklmilojevic/metla/internal/style"
)

const osDarwin = "darwin"

func newScheduleCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schedule",
		Short: "Manage periodic background sweeps (launchd on macOS, systemd on Linux)",
		Long: `schedule installs, removes, prints, or inspects a periodic OS job that runs
` + "`metla sweep --yes --if-needed`" + ` at low CPU and I/O priority (launchd
LaunchAgent on macOS, systemd user timer on Linux). The default interval is 5
minutes; each run only checks free space and exits unless the disk is low or
the last full sweep is older than sweep.full_interval (default 1h).

If you manage metla with Home Manager, set ` + "`programs.metla.schedule.enable = true`" + `
in your Nix configuration instead of using ` + "`schedule install`" + `.`,
		ValidArgsFunction: noFiles,
	}
	cmd.AddCommand(
		newSchedulePrintCmd(a),
		newScheduleInstallCmd(a),
		newScheduleUninstallCmd(a),
		newScheduleStatusCmd(a),
	)
	return cmd
}

func newSchedulePrintCmd(a *app) *cobra.Command {
	var every string
	var runAtLoad bool
	var extraArgs []string
	cmd := &cobra.Command{
		Use:               "print",
		Short:             "Print the launchd plist or systemd unit files without installing",
		Args:              cobra.NoArgs,
		ValidArgsFunction: noFiles,
		RunE: func(*cobra.Command, []string) error {
			spec, err := buildScheduleSpec(every, runAtLoad, extraArgs)
			if err != nil {
				return err
			}
			if runtime.GOOS == osDarwin {
				say(a.stdout, schedule.RenderLaunchdPlist(spec))
				return nil
			}
			sayln(a.stdout, "# "+schedule.SystemdUnit+".service")
			say(a.stdout, schedule.RenderSystemdService(spec))
			sayln(a.stdout, "\n# "+schedule.SystemdUnit+".timer")
			say(a.stdout, schedule.RenderSystemdTimer(spec))
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&every, "every", "5m", "interval between free-space checks (minimum 5m, e.g. 5m, 15m, 1h)")
	fl.BoolVar(&runAtLoad, "run-at-load", false, "run immediately when the launchd agent loads")
	fl.StringArrayVar(&extraArgs, "arg", nil, "extra argument passed to `metla sweep` (repeatable)")
	return cmd
}

func newScheduleInstallCmd(a *app) *cobra.Command {
	var every string
	var runAtLoad, dryRun, force bool
	var extraArgs []string
	cmd := &cobra.Command{
		Use:               "install",
		Short:             "Install and start the periodic launchd agent or systemd timer",
		Args:              cobra.NoArgs,
		ValidArgsFunction: noFiles,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := buildScheduleSpec(every, runAtLoad, extraArgs)
			if err != nil {
				return err
			}
			if dryRun {
				if runtime.GOOS == osDarwin {
					say(a.stdout, schedule.RenderLaunchdPlist(spec))
				} else {
					say(a.stdout, schedule.RenderSystemdService(spec)+"\n"+schedule.RenderSystemdTimer(spec))
				}
				return nil
			}
			path, err := schedule.Install(cmd.Context(), spec, force)
			if err != nil {
				return err
			}
			sayf(a.stdout, "installed %s (every %s)\n", tilde(path), spec.Interval)
			if spec.LogDir != "" && runtime.GOOS == osDarwin {
				sayf(a.stdout, "logs: %s\n", tilde(spec.LogDir))
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&every, "every", "5m", "interval between free-space checks (minimum 5m, e.g. 5m, 15m, 1h)")
	fl.BoolVar(&runAtLoad, "run-at-load", false, "run immediately when the launchd agent loads")
	fl.StringArrayVar(&extraArgs, "arg", nil, "extra argument passed to `metla sweep` (repeatable)")
	fl.BoolVarP(&dryRun, "dry-run", "n", false, "print the generated schedule without installing")
	fl.BoolVarP(&force, "force", "f", false, "overwrite even if managed by Nix/Home Manager")
	return cmd
}

func newScheduleUninstallCmd(a *app) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:               "uninstall",
		Short:             "Stop and remove the periodic launchd agent or systemd timer",
		Args:              cobra.NoArgs,
		ValidArgsFunction: noFiles,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := schedule.Uninstall(cmd.Context(), force)
			if err != nil {
				return err
			}
			sayf(a.stdout, "removed %s\n", tilde(path))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "remove even if managed by Nix/Home Manager")
	return cmd
}

func newScheduleStatusCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:               "status",
		Short:             "Show whether the periodic sweep schedule is installed and active",
		Args:              cobra.NoArgs,
		ValidArgsFunction: noFiles,
		RunE: func(cmd *cobra.Command, _ []string) error {
			stateDir, err := config.StateDir()
			if err != nil {
				return err
			}
			info, err := schedule.Status(cmd.Context(), stateDir)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(a.stdout, info)
			}
			sayf(a.stdout, "backend:   %s\n", info.Backend)
			sayf(a.stdout, "installed: %v", info.Installed)
			if info.NixManaged {
				say(a.stdout, " (Nix / Home Manager)")
			}
			sayln(a.stdout)
			sayf(a.stdout, "loaded:    %v\n", info.Loaded)
			if info.Path != "" {
				sayf(a.stdout, "path:      %s\n", tilde(info.Path))
			}
			if info.LogPath != "" {
				sayf(a.stdout, "log:       %s\n", tilde(info.LogPath))
			}
			ls := info.LastSweep
			if ls.LastRun.IsZero() {
				sayln(a.stdout, "last run:  never")
				return nil
			}
			sayf(a.stdout, "last run:  %s (pruned=%d removed=%d cleaned=%d freed~%s)\n",
				ls.LastRun.Format(time.RFC3339), ls.LastPruned, ls.LastRemoved, ls.LastCleaned, humanKB(ls.LastFreedKB))
			if len(ls.History) == 0 {
				sayln(a.stdout, "history:   none recorded yet (kept from the next full sweep on)")
				return nil
			}
			if ls.LastCleanRun.IsZero() {
				sayln(a.stdout, "cleaned:   nothing since history began")
			} else {
				sayf(a.stdout, "cleaned:   %s (%d targets, freed~%s)\n",
					ls.LastCleanRun.Format(time.RFC3339), ls.LastCleanCount, humanKB(ls.LastCleanFreedKB))
			}
			r := info.Last24h
			sayf(a.stdout, "last 24h:  %d full %s, %d cleaned something, freed~%s\n",
				r.Runs, style.Plural(r.Runs, "run", "runs"), r.CleanedRuns, humanKB(r.FreedKB))
			if !ls.LastPressureRun.IsZero() {
				result := "met its free-space target"
				if ls.LastPressureMissed {
					result = fmt.Sprintf("missed its free-space target (%s free, target %s)",
						humanBytes(ls.LastPressureFreeAfter), humanBytes(ls.LastPressureTarget))
				}
				sayf(a.stdout, "pressure:  last run %s %s\n", ls.LastPressureRun.Format(time.RFC3339), result)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print status as JSON")
	return cmd
}

func buildScheduleSpec(every string, runAtLoad bool, extraArgs []string) (schedule.Spec, error) {
	d, err := parseAge(every)
	if err != nil {
		return schedule.Spec{}, usageErr("--every: %v", err)
	}
	spec, err := schedule.DefaultSpec(d, runAtLoad, extraArgs)
	if err != nil {
		return schedule.Spec{}, usageErr("%v", err)
	}
	return spec, nil
}
