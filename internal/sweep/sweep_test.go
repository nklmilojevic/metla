package sweep

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/metla/internal/clean"
	"github.com/nklmilojevic/metla/internal/config"
	"github.com/nklmilojevic/metla/internal/gittest"
	"github.com/nklmilojevic/metla/internal/scan"
)

const cargoTag = "Signature: 8a477f597d28d172789f06886806bc55\n# This file is a cache directory tag created by cargo.\n"

func writeFile(t *testing.T, p, body string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		_ = os.Chtimes(p, mtime, mtime)
		_ = os.Chtimes(filepath.Dir(p), mtime, mtime)
	}
}

func newTestConfig(t *testing.T, root string) *config.Config {
	t.Helper()
	t.Setenv("METLA_CONFIG", filepath.Join(t.TempDir(), "none.toml"))
	t.Setenv("METLA_ROOTS", root)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	zero := 0
	off := false
	cfg.Sweep.MinSizeMB = &zero
	cfg.Sweep.System = &off // keep host caches out of unit test
	return cfg
}

func TestSweepAgeAndPressure(t *testing.T) {
	root := gittest.TempDir(t)
	stateDir := t.TempDir()
	now := time.Now()

	// Create one repo with a prunable entry, plus two standalone cargo targets:
	// one 2 hours old and one 48 hours old.
	repo := gittest.New(t, filepath.Join(root, "org", "app"))
	gone := repo.Worktree(filepath.Join(root, "org", "app-gone"), "gone")
	if err := os.RemoveAll(gone.Dir); err != nil {
		t.Fatal(err)
	}

	oldTarget := filepath.Join(root, "org", "app-wt", ".target-old")
	recentTarget := filepath.Join(root, "org", "app-wt", ".target-recent")
	writeFile(t, filepath.Join(oldTarget, "CACHEDIR.TAG"), cargoTag, now.Add(-48*time.Hour))
	writeFile(t, filepath.Join(recentTarget, "CACHEDIR.TAG"), cargoTag, now.Add(-2*time.Hour))
	_ = os.Chtimes(oldTarget, now.Add(-48*time.Hour), now.Add(-48*time.Hour))
	_ = os.Chtimes(recentTarget, now.Add(-2*time.Hour), now.Add(-2*time.Hour))

	cfg := newTestConfig(t, root)

	// 1. Healthy disk (200 GB free): artifact_age = 24h -> cleans only .target-old and prunes gone.
	rep, err := Run(context.Background(), Options{
		Roots:       []string{root},
		Config:      cfg,
		StateDir:    stateDir,
		Busy:        func(string) []scan.Proc { return nil },
		FreeBytesFn: func(string) (uint64, error) { return 200 << 30, nil },
		Now:         now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Pressure {
		t.Errorf("expected no pressure with 200 GB free")
	}
	if len(rep.Pruned) != 1 {
		t.Errorf("pruned = %+v, want 1 repo", rep.Pruned)
	}
	if _, err := os.Stat(oldTarget); err == nil {
		t.Errorf(".target-old should have been cleaned")
	}
	if _, err := os.Stat(recentTarget); err != nil {
		t.Errorf(".target-recent (2h old) should be kept under healthy disk")
	}

	// 2. Low disk (10 GB free < 40 GB): enters pressure mode -> pressure_artifact_age = 1h -> cleans .target-recent!
	rep, err = Run(context.Background(), Options{
		Roots:       []string{root},
		Config:      cfg,
		StateDir:    stateDir,
		Busy:        func(string) []scan.Proc { return nil },
		FreeBytesFn: func(string) (uint64, error) { return 10 << 30, nil },
		Now:         now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Pressure {
		t.Errorf("expected pressure mode with 10 GB free")
	}
	if _, err := os.Stat(recentTarget); err == nil {
		t.Errorf(".target-recent (2h old) should be cleaned in pressure mode")
	}
	st := LoadState(stateDir)
	if !st.LastPressure || st.LastCleaned != 1 {
		t.Errorf("persisted state = %+v", st)
	}
}

func TestSweepSkipsWhenLocked(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()
	lock, err := clean.TryLock(filepath.Join(stateDir, "sweep.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	cfg := newTestConfig(t, root)
	rep, err := Run(context.Background(), Options{
		Roots:    []string{root},
		Config:   cfg,
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.SkippedLocked {
		t.Errorf("expected SkippedLocked=true when lock is held")
	}
}

func TestSweepSystemCooldown(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()
	now := time.Now()
	cfg := newTestConfig(t, root)
	on := true
	cfg.Sweep.System = &on
	cfg.Clean.Kinds = []string{string(clean.KindCargo)} // avoid touching real host system tools

	// Save a recent LastSystemClean 2h ago; cooldown is 24h.
	if err := saveState(stateDir, State{LastSystemClean: now.Add(-2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}

	rep, err := Run(context.Background(), Options{
		Roots:       []string{root},
		Config:      cfg,
		StateDir:    stateDir,
		DryRun:      true,
		Busy:        func(string) []scan.Proc { return nil },
		FreeBytesFn: func(string) (uint64, error) { return 200 << 30, nil },
		Now:         now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.SystemRan || rep.SystemSkipped == "" {
		t.Errorf("expected system skipped by cooldown: ran=%v skipped=%q", rep.SystemRan, rep.SystemSkipped)
	}

	// Under disk pressure, cooldown is bypassed.
	rep, err = Run(context.Background(), Options{
		Roots:       []string{root},
		Config:      cfg,
		StateDir:    stateDir,
		DryRun:      true,
		Busy:        func(string) []scan.Proc { return nil },
		FreeBytesFn: func(string) (uint64, error) { return 10 << 30, nil },
		Now:         now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.SystemRan || !rep.Pressure {
		t.Errorf("expected pressure mode to bypass system cooldown: ran=%v pressure=%v", rep.SystemRan, rep.Pressure)
	}
}
