// Package config loads ~/.config/metla/config.toml. Flags override the file,
// and METLA_ROOTS overrides its roots.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/nklmilojevic/metla/internal/clean"
	"github.com/nklmilojevic/metla/internal/discover"
	"github.com/nklmilojevic/metla/internal/scan"
)

// DefaultMaxDepth reaches ~/dev/<org>/<repo> with room to spare.
const DefaultMaxDepth = 3

// Sweep defaults tuned for safe hourly background housekeeping.
const (
	DefaultCleanMinSizeMB      = 1
	DefaultSweepMinSizeMB      = 50
	DefaultSweepLowDiskGB      = 40
	DefaultSweepRelaxedFreeGB  = 120
	DefaultSweepTargetFreeGB   = 80
	DefaultSweepFullInterval   = "1h"
	DefaultSweepWorktreeAge    = "7d"
	DefaultSweepArtifactAge    = "24h"
	DefaultSweepSystemCooldown = "24h"
	DefaultSweepSystemAge      = "7d"
	DefaultPressureArtifactAge = "1h"
	DefaultPressureSystemAge   = "24h"
)

// CleanConfig controls `metla clean` defaults.
type CleanConfig struct {
	// System includes global developer caches (kache, go, homebrew, nix,
	// simulator, xcode-derived, npm) by default when no path args are given.
	System bool `toml:"system"`
	// Kinds restricts default cleaning to these kinds when non-empty.
	Kinds []string `toml:"kinds"`
	// SkipKinds excludes these kinds from clean and sweep runs.
	SkipKinds []string `toml:"skip_kinds"`
	// MinSizeMB skips targets smaller than this many MB.
	MinSizeMB *int `toml:"min_size_mb"`
}

// SweepConfig controls `metla sweep` (designed for periodic launchd / systemd runs).
type SweepConfig struct {
	// Prune runs `git worktree prune` on each sweep. Default: true.
	Prune *bool `toml:"prune"`
	// RemoveSafe removes linked worktrees with verdict `safe` older than WorktreeAge.
	// Default: false (opt-in).
	RemoveSafe bool `toml:"remove_safe"`
	// DeleteBranch deletes proven-merged branches when RemoveSafe removes a worktree.
	DeleteBranch bool `toml:"delete_branch"`
	// WorktreeAge is the minimum idle age before RemoveSafe deletes a worktree.
	WorktreeAge string `toml:"worktree_age"`
	// ArtifactAge is the minimum idle age for project build artifacts when at
	// least RelaxedFreeGB is free.
	ArtifactAge string `toml:"artifact_age"`
	// RelaxedFreeGB is the free space at and above which ArtifactAge applies.
	// Between LowDiskGB and here the age slides linearly down to
	// PressureArtifactAge.
	RelaxedFreeGB *int `toml:"relaxed_free_gb"`
	// TargetFreeGB is the free space disk-pressure mode cleans toward,
	// escalating to younger artifacts until it is reached. 0 disables it.
	TargetFreeGB *int `toml:"target_free_gb"`
	// FullInterval is how often `sweep --if-needed` runs a full sweep while
	// free space stays above LowDiskGB.
	FullInterval string `toml:"full_interval"`
	// MinSizeMB skips build artifacts and caches smaller than this many MB during sweep.
	MinSizeMB *int `toml:"min_size_mb"`
	// System includes global developer caches during sweep. Default: true.
	System *bool `toml:"system"`
	// SystemCooldown limits global cache sweeps when disk space is healthy.
	SystemCooldown string `toml:"system_cooldown"`
	// SystemAge is passed to age-aware system cleaners (kache gc, brew --prune, nix).
	SystemAge string `toml:"system_age"`
	// LowDiskGB enables disk-pressure mode when available space is below this many GB.
	LowDiskGB *int `toml:"low_disk_gb"`
	// PressureArtifactAge replaces ArtifactAge during disk-pressure mode.
	PressureArtifactAge string `toml:"pressure_artifact_age"`
	// PressureSystemAge replaces SystemAge during disk-pressure mode.
	PressureSystemAge string `toml:"pressure_system_age"`
}

// Config is the file's content, with defaults filled in.
type Config struct {
	// Roots are the directories scanned when no path is given.
	Roots []string `toml:"roots"`
	// MaxDepth is how many directory levels below a root to search.
	MaxDepth int `toml:"max_depth"`
	// Skip are directory names never entered, on top of the built-in ones.
	Skip []string `toml:"skip"`
	// ProtectBranches are branch globs whose worktrees are always kept.
	ProtectBranches []string `toml:"protect_branches"`
	// IgnoreDirty are file name globs whose changes do not count as dirty.
	IgnoreDirty []string `toml:"ignore_dirty"`
	// PRs looks up pull requests with gh for branches git cannot prove merged.
	PRs bool `toml:"prs"`
	// PatchLimit bounds squash and rebase detection; see scan.DefaultPatchLimit.
	PatchLimit int `toml:"patch_limit"`
	// Clean holds defaults for `metla clean`.
	Clean CleanConfig `toml:"clean"`
	// Sweep holds settings for periodic `metla sweep` runs.
	Sweep SweepConfig `toml:"sweep"`
}

// Path returns where the config file lives: $METLA_CONFIG, else
// $XDG_CONFIG_HOME/metla/config.toml, else ~/.config/metla/config.toml.
func Path() (string, error) {
	if p := os.Getenv("METLA_CONFIG"); p != "" {
		return p, nil
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "metla", "config.toml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "metla", "config.toml"), nil
}

// StateDir returns where metla stores lock files and sweep state:
// $METLA_STATE_DIR, else $XDG_STATE_HOME/metla, else ~/Library/Caches/metla
// on macOS or ~/.local/state/metla on other platforms.
func StateDir() (string, error) {
	if p := os.Getenv("METLA_STATE_DIR"); p != "" {
		return p, nil
	}
	if x := os.Getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "metla"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Caches", "metla"), nil
	}
	return filepath.Join(home, ".local", "state", "metla"), nil
}

// LogDir returns the default log directory for scheduled sweeps.
func LogDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Logs", "metla"), nil
	}
	if x := os.Getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "metla"), nil
	}
	return filepath.Join(home, ".local", "state", "metla"), nil
}

// Load reads the config file, which may be missing.
func Load() (*Config, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	c := &Config{}
	md, err := toml.DecodeFile(path, c)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("%s: %w", path, err)
	default:
		if keys := md.Undecoded(); len(keys) > 0 {
			return nil, fmt.Errorf("%s: unknown key %q", path, keys[0].String())
		}
	}
	if env := os.Getenv("METLA_ROOTS"); env != "" {
		c.Roots = filepath.SplitList(env)
	}
	return c, c.fill()
}

func (c *Config) fill() error {
	if len(c.Roots) == 0 {
		c.Roots = []string{"~/dev"}
	}
	for i, r := range c.Roots {
		p, err := Expand(r)
		if err != nil {
			return err
		}
		c.Roots[i] = p
	}
	if c.MaxDepth == 0 {
		c.MaxDepth = DefaultMaxDepth
	}
	if c.MaxDepth < 0 {
		return fmt.Errorf("max_depth must not be negative, got %d", c.MaxDepth)
	}
	c.Skip = append(append([]string{}, discover.DefaultSkip...), c.Skip...)
	if c.ProtectBranches == nil {
		c.ProtectBranches = scan.DefaultProtect
	}
	if c.IgnoreDirty == nil {
		c.IgnoreDirty = scan.DefaultIgnoreDirty
	}
	for _, g := range append(append([]string{}, c.ProtectBranches...), c.IgnoreDirty...) {
		if _, err := filepath.Match(g, ""); err != nil {
			return fmt.Errorf("bad glob %q: %w", g, err)
		}
	}
	if c.PatchLimit == 0 {
		c.PatchLimit = scan.DefaultPatchLimit
	}
	if err := c.Clean.fill(); err != nil {
		return err
	}
	return c.Sweep.fill()
}

func (cc *CleanConfig) fill() error {
	for _, k := range append(append([]string{}, cc.Kinds...), cc.SkipKinds...) {
		if !clean.ValidKind(clean.Kind(k)) {
			return fmt.Errorf("clean: unknown kind %q", k)
		}
	}
	if cc.MinSizeMB == nil {
		v := DefaultCleanMinSizeMB
		cc.MinSizeMB = &v
	}
	if *cc.MinSizeMB < 0 {
		return fmt.Errorf("clean.min_size_mb must not be negative, got %d", *cc.MinSizeMB)
	}
	return nil
}

func (sc *SweepConfig) fill() error {
	if sc.Prune == nil {
		v := true
		sc.Prune = &v
	}
	if sc.System == nil {
		v := true
		sc.System = &v
	}
	if sc.MinSizeMB == nil {
		v := DefaultSweepMinSizeMB
		sc.MinSizeMB = &v
	}
	if *sc.MinSizeMB < 0 {
		return fmt.Errorf("sweep.min_size_mb must not be negative, got %d", *sc.MinSizeMB)
	}
	if sc.LowDiskGB == nil {
		v := DefaultSweepLowDiskGB
		sc.LowDiskGB = &v
	}
	if *sc.LowDiskGB < 0 {
		return fmt.Errorf("sweep.low_disk_gb must not be negative, got %d", *sc.LowDiskGB)
	}
	if err := fillGB(&sc.RelaxedFreeGB, DefaultSweepRelaxedFreeGB, "sweep.relaxed_free_gb"); err != nil {
		return err
	}
	if err := fillGB(&sc.TargetFreeGB, DefaultSweepTargetFreeGB, "sweep.target_free_gb"); err != nil {
		return err
	}
	fillDefault(&sc.FullInterval, DefaultSweepFullInterval)
	fillDefault(&sc.WorktreeAge, DefaultSweepWorktreeAge)
	fillDefault(&sc.ArtifactAge, DefaultSweepArtifactAge)
	fillDefault(&sc.SystemCooldown, DefaultSweepSystemCooldown)
	fillDefault(&sc.SystemAge, DefaultSweepSystemAge)
	fillDefault(&sc.PressureArtifactAge, DefaultPressureArtifactAge)
	fillDefault(&sc.PressureSystemAge, DefaultPressureSystemAge)
	for name, raw := range map[string]string{
		"sweep.worktree_age":          sc.WorktreeAge,
		"sweep.artifact_age":          sc.ArtifactAge,
		"sweep.system_cooldown":       sc.SystemCooldown,
		"sweep.system_age":            sc.SystemAge,
		"sweep.pressure_artifact_age": sc.PressureArtifactAge,
		"sweep.pressure_system_age":   sc.PressureSystemAge,
		"sweep.full_interval":         sc.FullInterval,
	} {
		if _, err := ParseAge(raw); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func fillGB(dst **int, def int, name string) error {
	if *dst == nil {
		*dst = &def
	}
	if **dst < 0 {
		return fmt.Errorf("%s must not be negative, got %d", name, **dst)
	}
	return nil
}

func fillDefault(dst *string, def string) {
	if *dst == "" {
		*dst = def
	}
}

// ParseAge accepts Go durations plus a d (day) and w (week) suffix.
func ParseAge(s string) (time.Duration, error) {
	for suffix, unit := range map[string]time.Duration{"d": 24 * time.Hour, "w": 7 * 24 * time.Hour} {
		if n, ok := strings.CutSuffix(s, suffix); ok {
			v, err := strconv.Atoi(n)
			if err != nil || v < 0 {
				return 0, fmt.Errorf("bad age %q", s)
			}
			return time.Duration(v) * unit, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("bad age %q", s)
	}
	return d, nil
}

// Expand replaces a leading ~ with the home directory.
func Expand(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
}
