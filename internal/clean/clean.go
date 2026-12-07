package clean

import (
	"context"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Find discovers cleanable project artifacts and/or system caches according to
// opts, measures their size, age, and busy processes in parallel, and returns
// them sorted largest-first.
func Find(ctx context.Context, opts FindOptions) []Target {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
		opts.Now = now
	}
	want := resolveKinds(opts)

	var candidates []Target
	if hasAny(want, ProjectKinds) {
		candidates = append(candidates, discoverProjectTargets(opts, want)...)
	}
	if hasAny(want, SystemKinds) {
		candidates = append(candidates, discoverSystemTargets(ctx, opts, want)...)
	}

	out := make([]Target, len(candidates))
	sem := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i, c := range candidates {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			t := c
			if !premeasured(t.Kind) {
				if t.SizeKB == 0 {
					t.SizeKB = sizeKB(ctx, t.TargetDir)
				}
				if t.LastBuilt.IsZero() {
					t.LastBuilt = lastBuilt(t.TargetDir)
				}
				t.Busy = append(t.Busy, checkTargetBusy(t, opts.Busy, opts.PackageInstalls)...)
			}
			if !t.LastBuilt.IsZero() {
				t.AgeDays = max(0, int(now.Sub(t.LastBuilt).Hours()/24))
			}
			out[i] = t
		})
	}
	wg.Wait()

	sort.Slice(out, func(i, j int) bool {
		if out[i].SizeKB != out[j].SizeKB {
			return out[i].SizeKB > out[j].SizeKB
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].TargetDir < out[j].TargetDir
	})
	return out
}

// Run executes the cleanup action for target t and returns an estimate of the
// kilobytes freed.
func Run(ctx context.Context, t Target, opts CleanOptions) (int64, error) {
	if t.cleanFn == nil {
		return 0, nil
	}
	freed, err := t.cleanFn(ctx, opts)
	if err != nil {
		return 0, err
	}
	if freed > 0 {
		return freed, nil
	}
	// Full-removal project targets (cargo, swift, xcode, node, zig, python)
	// reclaim their full measured SizeKB.
	if !t.AgeManaged {
		return t.SizeKB, nil
	}
	return 0, nil
}

// Eligible reports whether target t passes minSizeKB and minAge filters.
// Age-managed cleaners (kache gc, brew --prune, nix --delete-older-than,
// duplicate simulator runtimes) handle minAge internally.
func (t Target) Eligible(minSizeKB int64, minAge time.Duration, now time.Time) bool {
	if t.SizeKB < minSizeKB {
		return false
	}
	if t.Kind == KindSimData {
		// Erasing a simulator loses app state that cannot be rebuilt, so it
		// always needs a known last boot and an age, even when none is asked.
		if minAge <= 0 {
			minAge = SimDataDefaultAge
		}
		return !t.LastBuilt.IsZero() && now.Sub(t.LastBuilt) >= minAge
	}
	if minAge > 0 && !t.AgeManaged {
		if t.LastBuilt.IsZero() || now.Sub(t.LastBuilt) < minAge {
			return false
		}
	}
	return true
}

func resolveKinds(opts FindOptions) map[Kind]bool {
	want := map[Kind]bool{}
	switch {
	case len(opts.Kinds) > 0:
		for k, on := range opts.Kinds {
			if on {
				want[k] = true
			}
		}
	case opts.OnlySys:
		for _, k := range SystemKinds {
			want[k] = true
		}
	default:
		for _, k := range ProjectKinds {
			want[k] = true
		}
		if opts.IncludeSys {
			for _, k := range SystemKinds {
				want[k] = true
			}
		}
	}
	for k, off := range opts.SkipKinds {
		if off {
			delete(want, k)
		}
	}
	return want
}

func hasAny(m map[Kind]bool, ks []Kind) bool {
	for _, k := range ks {
		if m[k] {
			return true
		}
	}
	return false
}

func sizeKB(ctx context.Context, path string) int64 {
	out, err := exec.CommandContext(ctx, "du", "-sk", path).Output()
	if err != nil {
		return 0
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return 0
	}
	kb, _ := strconv.ParseInt(f[0], 10, 64)
	return kb
}
