package clean

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/metla/internal/scan"
)

const osDarwin = "darwin"

func discoverSystemTargets(ctx context.Context, opts FindOptions, want map[Kind]bool) []Target {
	var out []Target
	if want[KindXcodeDerived] && runtime.GOOS == osDarwin {
		out = append(out, findGlobalXcodeDerived(opts.Busy)...)
	}
	if want[KindSimulator] && runtime.GOOS == osDarwin {
		out = append(out, findSimulatorTargets(ctx, opts.OlderThan, opts.Now)...)
	}
	if want[KindSimData] && runtime.GOOS == osDarwin {
		out = append(out, findSimDataTargets(ctx, opts.Now)...)
	}
	if want[KindKache] {
		if t, ok := findKacheTarget(); ok {
			out = append(out, t)
		}
	}
	if want[KindGo] {
		if t, ok := findGoCacheTarget(ctx); ok {
			out = append(out, t)
		}
	}
	if want[KindHomebrew] {
		if t, ok := findHomebrewTarget(ctx); ok {
			out = append(out, t)
		}
	}
	if want[KindNix] {
		if t, ok := findNixTarget(ctx); ok {
			out = append(out, t)
		}
	}
	if want[KindNPM] {
		if t, ok := findNPMTarget(); ok {
			out = append(out, t)
		}
	}
	return out
}

// findGlobalXcodeDerived inspects each project directory under
// ~/Library/Developer/Xcode/DerivedData individually so busy or recent
// workspaces are spared.
func findGlobalXcodeDerived(busyFn func(string) []scan.Proc) []Target {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return findGlobalXcodeDerivedIn(filepath.Join(home, "Library", "Developer", "Xcode", "DerivedData"), busyFn)
}

func findGlobalXcodeDerivedIn(root string, busyFn func(string) []scan.Proc) []Target {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []Target
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(root, e.Name())
		if !isRealDir(p) {
			continue
		}
		var wsBusy []scan.Proc
		if ws := parsePlistWorkspacePath(filepath.Join(p, "info.plist")); ws != "" && busyFn != nil {
			for _, proc := range busyFn(ws) {
				if buildsKind(KindXcode, proc.Command) {
					wsBusy = append(wsBusy, proc)
				}
			}
		}
		out = append(out, Target{
			Kind:      KindXcodeDerived,
			Scope:     ScopeSystem,
			Dir:       p,
			TargetDir: p,
			Label:     e.Name(),
			Busy:      wsBusy,
			cleanFn: func(context.Context, CleanOptions) (int64, error) {
				return 0, removeVerifiedDir(p, isRealDir)
			},
		})
	}
	return out
}

// parsePlistWorkspacePath extracts the WorkspacePath value from Xcode's XML
// info.plist without invoking external tools.
func parsePlistWorkspacePath(plistPath string) string {
	b, err := os.ReadFile(plistPath)
	if err != nil {
		return ""
	}
	const key = "<key>WorkspacePath</key>"
	_, after, ok := strings.Cut(string(b), key)
	if !ok {
		return ""
	}
	_, after, ok = strings.Cut(after, "<string>")
	if !ok {
		return ""
	}
	val, _, ok := strings.Cut(after, "</string>")
	if !ok {
		return ""
	}
	return strings.TrimSpace(val)
}

type simRuntime struct {
	Identifier         string `json:"identifier"`
	Build              string `json:"build"`
	Version            string `json:"version"`
	PlatformIdentifier string `json:"platformIdentifier"`
	RuntimeIdentifier  string `json:"runtimeIdentifier"`
	State              string `json:"state"`
	Deletable          bool   `json:"deletable"`
	SizeBytes          int64  `json:"sizeBytes"`
	LastUsedAt         string `json:"lastUsedAt"`
}

type simDevicesResp struct {
	Devices map[string][]simDevice `json:"devices"`
}

type simDevice struct {
	UDID         string `json:"udid"`
	Name         string `json:"name"`
	State        string `json:"state"`
	IsAvailable  bool   `json:"isAvailable"`
	DataPath     string `json:"dataPath"`
	DataSize     int64  `json:"dataPathSize"`
	LastBootedAt string `json:"lastBootedAt"`
	LastUsedAt   string `json:"lastUsedAt"`
}

// bootedReportKB is the data size above which a booted simulator, which is
// never touched, is still listed so the user knows to shut it down.
const bootedReportKB = 10 << 20

// xcrunCmd runs Apple's xcrun with DEVELOPER_DIR and SDKROOT cleared. Inside
// a Nix dev shell both point at a stub SDK and the xcrun on PATH has no
// simctl, which would make simulator discovery silently find nothing.
func xcrunCmd(ctx context.Context, args ...string) (*exec.Cmd, error) {
	bin := "/usr/bin/xcrun"
	if _, err := os.Stat(bin); err != nil {
		if bin, err = exec.LookPath("xcrun"); err != nil {
			return nil, err
		}
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "DEVELOPER_DIR=") || strings.HasPrefix(kv, "SDKROOT=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	return cmd, nil
}

func xcrunOutput(ctx context.Context, args ...string) ([]byte, error) {
	cmd, err := xcrunCmd(ctx, args...)
	if err != nil {
		return nil, err
	}
	return cmd.Output()
}

func runXcrun(ctx context.Context, args ...string) error {
	cmd, err := xcrunCmd(ctx, args...)
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return cmdErr(err, stderr.Bytes())
	}
	return nil
}

func findSimulatorTargets(ctx context.Context, minAge time.Duration, now time.Time) []Target {
	rtOut, err := xcrunOutput(ctx, "simctl", "runtime", "list", "-j")
	if err != nil {
		return nil
	}
	bootedOut, _ := xcrunOutput(ctx, "simctl", "list", "devices", "booted", "-j")
	unavailOut, _ := xcrunOutput(ctx, "simctl", "list", "devices", "unavailable", "-j")

	return selectSimulatorTargets(rtOut, bootedOut, unavailOut, minAge, now, runXcrun)
}

func findSimDataTargets(ctx context.Context, now time.Time) []Target {
	out, err := xcrunOutput(ctx, "simctl", "list", "devices", "-j")
	if err != nil {
		return nil
	}
	return selectSimDataTargets(out, now, runXcrun)
}

// selectSimDataTargets returns one target per available, shut-down device
// with data, erased with simctl erase; age and size limits are left to
// Eligible. A booted device is never erased: above bootedReportKB it is
// returned Blocked so the report can say how much it holds.
func selectSimDataTargets(devicesJSON []byte, now time.Time, runSimctl func(ctx context.Context, args ...string) error) []Target {
	var resp simDevicesResp
	if json.Unmarshal(devicesJSON, &resp) != nil {
		return nil
	}
	var out []Target
	for rtID, devs := range resp.Devices {
		for _, d := range devs {
			kb := d.DataSize / 1024
			if !d.IsAvailable || d.UDID == "" || kb == 0 {
				continue
			}
			booted := d.State != "Shutdown"
			if booted && kb < bootedReportKB {
				continue
			}
			label := fmt.Sprintf("%s (%s) %s", d.Name, simRuntimeName(rtID), d.UDID)
			last := parseSimTime(d.LastBootedAt)
			if last.IsZero() {
				last = parseSimTime(d.LastUsedAt)
			}
			if last.IsZero() && d.DataPath != "" {
				if info, err := os.Stat(d.DataPath); err == nil {
					last = info.ModTime()
				}
			}
			udid := d.UDID
			t := Target{
				Kind:      KindSimData,
				Scope:     ScopeSystem,
				Dir:       label,
				TargetDir: d.DataPath,
				Label:     label,
				SizeKB:    kb,
				LastBuilt: last,
				cleanFn: func(ctx context.Context, _ CleanOptions) (int64, error) {
					return 0, runSimctl(ctx, "simctl", "erase", udid)
				},
			}
			if booted {
				t.Blocked = strings.ToLower(d.State) + "; shut down to reclaim"
				t.cleanFn = nil
			}
			if !last.IsZero() {
				t.AgeDays = max(0, int(now.Sub(last).Hours()/24))
			}
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SizeKB > out[j].SizeKB })
	return out
}

// simRuntimeName turns com.apple.CoreSimulator.SimRuntime.iOS-18-2 into iOS 18.2.
func simRuntimeName(id string) string {
	name := id[strings.LastIndexByte(id, '.')+1:]
	plat, ver, ok := strings.Cut(name, "-")
	if !ok {
		return name
	}
	return plat + " " + strings.ReplaceAll(ver, "-", ".")
}

func selectSimulatorTargets(
	rtJSON, bootedJSON, unavailJSON []byte,
	minAge time.Duration,
	now time.Time,
	runSimctl func(ctx context.Context, args ...string) error,
) []Target {
	var rtMap map[string]simRuntime
	if err := json.Unmarshal(rtJSON, &rtMap); err != nil {
		return nil
	}
	bootedRuntimes := map[string]bool{}
	var booted simDevicesResp
	if len(bootedJSON) > 0 && json.Unmarshal(bootedJSON, &booted) == nil {
		for rtID, devs := range booted.Devices {
			if len(devs) > 0 {
				bootedRuntimes[rtID] = true
			}
		}
	}

	// Group Ready runtimes by (platform, version) to spot superseded duplicates,
	// and count total Ready runtimes per platform so we never remove the sole
	// runtime for a platform.
	type pvKey struct{ platform, version string }
	byPV := map[pvKey][]simRuntime{}
	byPlatform := map[string]int{}
	for _, rt := range rtMap {
		if rt.State != "Ready" {
			continue
		}
		k := pvKey{rt.PlatformIdentifier, rt.Version}
		byPV[k] = append(byPV[k], rt)
		byPlatform[rt.PlatformIdentifier]++
	}

	// Sort (platform, version) groups newest-used first so the most active
	// runtime for a platform is always visited and kept before older versions
	// are considered for pruning.
	groups := make([][]simRuntime, 0, len(byPV))
	for _, rts := range byPV {
		sort.Slice(rts, func(i, j int) bool {
			ti := parseSimTime(rts[i].LastUsedAt)
			tj := parseSimTime(rts[j].LastUsedAt)
			if !ti.Equal(tj) {
				return ti.After(tj) // newest first
			}
			return rts[i].Build > rts[j].Build
		})
		groups = append(groups, rts)
	}
	sort.Slice(groups, func(i, j int) bool {
		ti := parseSimTime(groups[i][0].LastUsedAt)
		tj := parseSimTime(groups[j][0].LastUsedAt)
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return groups[i][0].Version > groups[j][0].Version
	})

	var out []Target
	keptPerPlatform := map[string]int{}
	for _, rts := range groups {
		for idx, rt := range rts {
			lastUsed := parseSimTime(rt.LastUsedAt)
			isDuplicate := idx > 0
			// Never delete non-deletable runtimes or runtimes used in the last hour.
			if !rt.Deletable || (!lastUsed.IsZero() && now.Sub(lastUsed) < time.Hour) {
				keptPerPlatform[rt.PlatformIdentifier]++
				continue
			}
			// Keep the newest runtime of a (platform, version) unless minAge is
			// explicitly set, it is older than minAge, not booted, and another
			// runtime for the same platform remains.
			if !isDuplicate {
				canPruneOld := minAge > 0 &&
					!lastUsed.IsZero() &&
					now.Sub(lastUsed) >= minAge &&
					!bootedRuntimes[rt.RuntimeIdentifier] &&
					byPlatform[rt.PlatformIdentifier] > 1 &&
					keptPerPlatform[rt.PlatformIdentifier] > 0
				if !canPruneOld {
					keptPerPlatform[rt.PlatformIdentifier]++
					continue
				}
			}

			id := rt.Identifier
			label := fmt.Sprintf("%s %s (%s)", simPlatformName(rt.PlatformIdentifier), rt.Version, rt.Build)
			if isDuplicate {
				label += " [duplicate]"
			}
			t := Target{
				Kind:       KindSimulator,
				Scope:      ScopeSystem,
				Dir:        label,
				TargetDir:  id,
				Label:      label,
				SizeKB:     rt.SizeBytes / 1024,
				LastBuilt:  lastUsed,
				AgeManaged: isDuplicate, // duplicates are always eligible regardless of --older-than
				cleanFn: func(ctx context.Context, _ CleanOptions) (int64, error) {
					if err := runSimctl(ctx, "simctl", "runtime", "delete", id); err != nil {
						return 0, err
					}
					return rt.SizeBytes / 1024, nil
				},
			}
			if !lastUsed.IsZero() {
				t.AgeDays = max(0, int(now.Sub(lastUsed).Hours()/24))
			}
			out = append(out, t)
			byPlatform[rt.PlatformIdentifier]--
		}
	}

	if t, ok := selectUnavailableSimDevices(unavailJSON, runSimctl); ok {
		out = append(out, t)
	}
	return out
}

func selectUnavailableSimDevices(
	unavailJSON []byte,
	runSimctl func(ctx context.Context, args ...string) error,
) (Target, bool) {
	var unavail simDevicesResp
	if len(unavailJSON) == 0 || json.Unmarshal(unavailJSON, &unavail) != nil {
		return Target{}, false
	}
	count := 0
	var sizeBytes int64
	for _, devs := range unavail.Devices {
		for _, d := range devs {
			count++
			sizeBytes += d.DataSize
		}
	}
	if count == 0 {
		return Target{}, false
	}
	kb := sizeBytes / 1024
	return Target{
		Kind:       KindSimulator,
		Scope:      ScopeSystem,
		Dir:        fmt.Sprintf("%d unavailable simulator devices", count),
		TargetDir:  "unavailable-devices",
		Label:      "unavailable simulator devices",
		SizeKB:     kb,
		AgeManaged: true,
		cleanFn: func(ctx context.Context, _ CleanOptions) (int64, error) {
			if err := runSimctl(ctx, "simctl", "delete", "unavailable"); err != nil {
				return 0, err
			}
			return kb, nil
		},
	}, true
}

func parseSimTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func simPlatformName(id string) string {
	switch id {
	case "com.apple.platform.iphonesimulator":
		return "iOS"
	case "com.apple.platform.appletvsimulator":
		return "tvOS"
	case "com.apple.platform.watchsimulator":
		return "watchOS"
	case "com.apple.platform.xrsimulator":
		return "visionOS"
	default:
		return id
	}
}

func findKacheTarget() (Target, bool) {
	bin, err := exec.LookPath("kache")
	if err != nil {
		return Target{}, false
	}
	dir := kacheCacheDir()
	if dir == "" || !isRealDir(dir) {
		return Target{}, false
	}
	return Target{
		Kind:       KindKache,
		Scope:      ScopeSystem,
		Dir:        dir,
		TargetDir:  dir,
		Label:      "kache compiler cache",
		AgeManaged: true,
		cleanFn: func(ctx context.Context, opts CleanOptions) (int64, error) {
			before := sizeKB(ctx, dir)
			var err error
			if opts.OlderThan > 0 {
				err = runCmd(ctx, bin, "gc", "--max-age", formatKacheDuration(opts.OlderThan))
			} else {
				err = runCmd(ctx, bin, "clean", "--cache", "--yes")
			}
			if err != nil {
				return 0, err
			}
			after := sizeKB(ctx, dir)
			return max(int64(0), before-after), nil
		},
	}, true
}

func kacheCacheDir() string {
	if p := os.Getenv("KACHE_DIR"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if runtime.GOOS == osDarwin {
		return filepath.Join(home, "Library", "Caches", "kache")
	}
	if x := os.Getenv("XDG_CACHE_HOME"); x != "" {
		return filepath.Join(x, "kache")
	}
	return filepath.Join(home, ".cache", "kache")
}

func formatKacheDuration(d time.Duration) string {
	if d >= 24*time.Hour && d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	}
	if d >= time.Hour {
		return fmt.Sprintf("%dh", max(1, int(d/time.Hour)))
	}
	return fmt.Sprintf("%dm", max(1, int(d/time.Minute)))
}

func findGoCacheTarget(ctx context.Context) (Target, bool) {
	bin, err := exec.LookPath("go")
	if err != nil {
		return Target{}, false
	}
	dir := os.Getenv("GOCACHE")
	if dir == "" {
		out, err := exec.CommandContext(ctx, bin, "env", "GOCACHE").Output()
		if err != nil {
			return Target{}, false
		}
		dir = strings.TrimSpace(string(out))
	}
	if dir == "" || dir == "off" || !isRealDir(dir) {
		return Target{}, false
	}
	return Target{
		Kind:      KindGo,
		Scope:     ScopeSystem,
		Dir:       dir,
		TargetDir: dir,
		Label:     "Go build cache",
		cleanFn: func(ctx context.Context, _ CleanOptions) (int64, error) {
			before := sizeKB(ctx, dir)
			if err := runCmd(ctx, bin, "clean", "-cache"); err != nil {
				return 0, err
			}
			after := sizeKB(ctx, dir)
			return max(int64(0), before-after), nil
		},
	}, true
}

func findHomebrewTarget(ctx context.Context) (Target, bool) {
	bin, err := exec.LookPath("brew")
	if err != nil {
		return Target{}, false
	}
	dir := os.Getenv("HOMEBREW_CACHE")
	if dir == "" {
		out, err := exec.CommandContext(ctx, bin, "--cache").Output()
		if err != nil {
			return Target{}, false
		}
		dir = strings.TrimSpace(string(out))
	}
	if dir == "" || !isRealDir(dir) {
		return Target{}, false
	}
	return Target{
		Kind:       KindHomebrew,
		Scope:      ScopeSystem,
		Dir:        dir,
		TargetDir:  dir,
		Label:      "Homebrew download cache",
		AgeManaged: true,
		cleanFn: func(ctx context.Context, opts CleanOptions) (int64, error) {
			before := sizeKB(ctx, dir)
			pruneArg := "--prune=all"
			if opts.OlderThan > 0 {
				days := max(1, int(opts.OlderThan.Hours()/24))
				pruneArg = fmt.Sprintf("--prune=%d", days)
			}
			if err := runCmd(ctx, bin, "cleanup", pruneArg, "-s"); err != nil {
				return 0, err
			}
			after := sizeKB(ctx, dir)
			return max(int64(0), before-after), nil
		},
	}, true
}

func findNixTarget(ctx context.Context) (Target, bool) {
	gcBin, err := exec.LookPath("nix-collect-garbage")
	if err != nil {
		return Target{}, false
	}
	storeBin, err := exec.LookPath("nix-store")
	if err != nil {
		return Target{}, false
	}
	deadKB := nixDeadSizeKB(ctx, storeBin)
	return Target{
		Kind:       KindNix,
		Scope:      ScopeSystem,
		Dir:        "/nix/store",
		TargetDir:  "/nix/store",
		Label:      "Nix dead store paths & old user profiles",
		SizeKB:     deadKB,
		AgeManaged: true,
		cleanFn: func(ctx context.Context, opts CleanOptions) (int64, error) {
			args := []string{"-d"}
			if opts.OlderThan > 0 {
				days := max(1, int(opts.OlderThan.Hours()/24))
				args = []string{"--delete-older-than", fmt.Sprintf("%dd", days)}
			}
			out, err := exec.CommandContext(ctx, gcBin, args...).CombinedOutput()
			if err != nil {
				return 0, cmdErr(err, out)
			}
			if freed := parseNixFreedKB(string(out)); freed > 0 {
				return freed, nil
			}
			return deadKB, nil
		},
	}, true
}

func nixDeadSizeKB(ctx context.Context, storeBin string) int64 {
	out, err := exec.CommandContext(ctx, storeBin, "--gc", "--print-dead").Output()
	if err != nil || len(out) == 0 {
		return 0
	}
	var paths []string
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			paths = append(paths, line)
		}
	}
	if len(paths) == 0 {
		return 0
	}
	var totalBytes int64
	const chunkSize = 200
	for i := 0; i < len(paths); i += chunkSize {
		end := min(i+chunkSize, len(paths))
		args := append([]string{"--query", "--size"}, paths[i:end]...)
		sout, err := exec.CommandContext(ctx, storeBin, args...).Output()
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(sout), "\n") {
			if n, err := strconv.ParseInt(strings.TrimSpace(line), 10, 64); err == nil {
				totalBytes += n
			}
		}
	}
	return totalBytes / 1024
}

// parseNixFreedKB parses the trailing "N store paths deleted, X.Y MiB freed"
// line that nix-collect-garbage prints.
func parseNixFreedKB(output string) int64 {
	for line := range strings.SplitSeq(output, "\n") {
		if !strings.Contains(line, "freed") {
			continue
		}
		fields := strings.Fields(line)
		for i := 0; i+2 < len(fields); i++ {
			if fields[i+2] != "freed" {
				continue
			}
			val, err := strconv.ParseFloat(fields[i], 64)
			if err != nil {
				continue
			}
			switch fields[i+1] {
			case "B", "bytes":
				return int64(val / 1024)
			case "KiB", "KB":
				return int64(val)
			case "MiB", "MB":
				return int64(val * 1024)
			case "GiB", "GB":
				return int64(val * 1024 * 1024)
			}
		}
	}
	return 0
}

func findNPMTarget() (Target, bool) {
	bin, err := exec.LookPath("npm")
	if err != nil {
		return Target{}, false
	}
	dir := os.Getenv("npm_config_cache")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Target{}, false
		}
		dir = filepath.Join(home, ".npm")
	}
	if !isRealDir(dir) {
		return Target{}, false
	}
	return Target{
		Kind:      KindNPM,
		Scope:     ScopeSystem,
		Dir:       dir,
		TargetDir: dir,
		Label:     "npm cache",
		cleanFn: func(ctx context.Context, _ CleanOptions) (int64, error) {
			before := sizeKB(ctx, dir)
			if err := runCmd(ctx, bin, "cache", "clean", "--force"); err != nil {
				return 0, err
			}
			after := sizeKB(ctx, dir)
			return max(int64(0), before-after), nil
		},
	}, true
}

func runCmd(ctx context.Context, bin string, args ...string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return cmdErr(err, stderr.Bytes())
	}
	return nil
}

func cmdErr(err error, out []byte) error {
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return errors.New(lastLine(msg))
	}
	return err
}
