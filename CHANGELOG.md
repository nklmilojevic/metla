# Changelog

## v0.4.0 - 2026-12-07

This release makes metla free disk space faster when space runs low. metla cleans toward a free-space target and reacts within minutes.

### New features

- The sweep now cleans toward the free-space target set by `sweep.target_free_gb`, and the schedule runs it every 5 minutes. Build directories that are not busy are cleaned sooner, so the disk stays free.

## v0.3.0 - 2026-12-01

This release lets `metla clean` remove more caches and adds scheduled sweeps. It also fixes a security issue in the terminal user interface.

### New features

- `metla clean` now frees more space from build and developer caches. Global caches are opt-in, and sweeps can run on a schedule.

### Fixes

- metla now ignores implausible terminal resize reports. This fixes a security issue in the terminal library.

## v0.2.0 - 2026-10-22

This release shows the progress of the `remove` and `clean` commands. You can see each result as it finishes.

### New features

- The `remove` and `clean` commands print each result as it finishes and show a live counter on stderr in a terminal. They run up to four repositories or projects at once, and the TUI shows removal progress.

## v0.1.0 - 2026-10-22

This first release of metla helps you remove finished git worktrees from the command line or a terminal interface. Nix users can install metla as a package or with the Home Manager module.

### New features

- metla scans every repository under the configured roots and gives each worktree a verdict: safe, review, unsafe, or keep. It removes the finished worktrees, so you free disk space without manual work.
