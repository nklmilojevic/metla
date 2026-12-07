// Package schedule generates and manages periodic OS schedules (launchd on
// macOS, systemd user timers on Linux) for `metla sweep`.
package schedule

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/metla/internal/config"
	"github.com/nklmilojevic/metla/internal/sweep"
)

const (
	osDarwin = "darwin"
	osLinux  = "linux"
)

// Identifiers shared with the Nix Home Manager module so `metla schedule status`
// works whether the agent was installed by metla or declaratively via Nix.
const (
	LaunchdLabel    = "dev.metla.sweep"
	SystemdUnit     = "metla-sweep"
	DefaultInterval = 5 * time.Minute
	MinInterval     = 5 * time.Minute
)

// Spec defines the generated background schedule.
type Spec struct {
	Binary    string
	Interval  time.Duration
	RunAtLoad bool
	ExtraArgs []string
	PATH      string
	LogDir    string
}

// SweepArgs are the arguments every scheduled run passes to metla. The timer
// fires often; --if-needed keeps all but the due runs to a statfs.
var SweepArgs = []string{"sweep", "--yes", "--if-needed"}

// Info describes the current schedule installation and last sweep run.
type Info struct {
	Backend    string       `json:"backend"`
	Path       string       `json:"path"`
	Installed  bool         `json:"installed"`
	NixManaged bool         `json:"nix_managed"`
	Loaded     bool         `json:"loaded"`
	LogPath    string       `json:"log_path"`
	LastSweep  sweep.State  `json:"last_sweep"`
	Last24h    sweep.Recent `json:"last_24h"`
}

// DefaultSpec builds a Spec for the running binary and user environment.
func DefaultSpec(interval time.Duration, runAtLoad bool, extraArgs []string) (Spec, error) {
	if interval == 0 {
		interval = DefaultInterval
	}
	if interval < MinInterval {
		return Spec{}, fmt.Errorf("interval must be at least %s, got %s", MinInterval, interval)
	}
	bin, err := os.Executable()
	if err != nil {
		return Spec{}, err
	}
	if resolved, err := filepath.EvalSymlinks(bin); err == nil {
		bin = resolved
	}
	logDir, err := config.LogDir()
	if err != nil {
		return Spec{}, err
	}
	home, _ := os.UserHomeDir()
	return Spec{
		Binary:    bin,
		Interval:  interval,
		RunAtLoad: runAtLoad,
		ExtraArgs: extraArgs,
		PATH:      BuildPATH(home, os.Getenv("PATH")),
		LogDir:    logDir,
	}, nil
}

// BuildPATH combines standard Nix, Homebrew, Cargo, and system bin directories
// with currentPATH so launchd/systemd finds git, cargo, go, brew, kache, nix,
// npm, and gh even with a minimal service environment.
func BuildPATH(home, currentPATH string) string {
	var dirs []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		dirs = append(dirs, p)
	}
	if home != "" {
		user := filepath.Base(home)
		add(filepath.Join(home, ".nix-profile", "bin"))
		add("/etc/profiles/per-user/" + user + "/bin")
		add(filepath.Join(home, ".cargo", "bin"))
		add(filepath.Join(home, ".local", "bin"))
		add(filepath.Join(home, "go", "bin"))
	}
	for _, p := range []string{
		"/run/current-system/sw/bin",
		"/nix/var/nix/profiles/default/bin",
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	} {
		add(p)
	}
	for p := range strings.SplitSeq(currentPATH, string(os.PathListSeparator)) {
		// Skip ephemeral Nix devShell store paths and project-local .direnv
		// directories that break after garbage collection or repo deletion;
		// stable Nix profile paths are already included above.
		if strings.HasPrefix(p, "/nix/store/") || strings.Contains(p, "/.direnv/") {
			continue
		}
		add(p)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// RenderLaunchdPlist returns a launchd LaunchAgent plist XML document.
func RenderLaunchdPlist(spec Spec) string {
	args := make([]string, 0, 1+len(SweepArgs)+len(spec.ExtraArgs))
	args = append(args, spec.Binary)
	args = append(args, SweepArgs...)
	args = append(args, spec.ExtraArgs...)

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	writeKeyString(&b, "Label", LaunchdLabel)
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, a := range args {
		b.WriteString("    <string>" + xmlEscape(a) + "</string>\n")
	}
	b.WriteString("  </array>\n")
	fmt.Fprintf(&b, "  <key>StartInterval</key>\n  <integer>%d</integer>\n", int(spec.Interval.Seconds()))
	if spec.RunAtLoad {
		b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	} else {
		b.WriteString("  <key>RunAtLoad</key>\n  <false/>\n")
	}
	writeKeyString(&b, "ProcessType", "Background")
	b.WriteString("  <key>LowPriorityIO</key>\n  <true/>\n")
	b.WriteString("  <key>Nice</key>\n  <integer>10</integer>\n")
	if spec.PATH != "" {
		b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
		b.WriteString("    <key>PATH</key>\n    <string>" + xmlEscape(spec.PATH) + "</string>\n")
		b.WriteString("  </dict>\n")
	}
	if spec.LogDir != "" {
		writeKeyString(&b, "StandardOutPath", filepath.Join(spec.LogDir, "sweep.log"))
		writeKeyString(&b, "StandardErrorPath", filepath.Join(spec.LogDir, "sweep.err.log"))
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func writeKeyString(b *strings.Builder, key, val string) {
	b.WriteString("  <key>" + xmlEscape(key) + "</key>\n")
	b.WriteString("  <string>" + xmlEscape(val) + "</string>\n")
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// RenderSystemdService returns the systemd user service unit content.
func RenderSystemdService(spec Spec) string {
	args := make([]string, 0, 1+len(SweepArgs)+len(spec.ExtraArgs))
	args = append(args, quoteSystemd(spec.Binary))
	args = append(args, SweepArgs...)
	for _, a := range spec.ExtraArgs {
		args = append(args, quoteSystemd(a))
	}
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=metla periodic workspace and cache sweep\n\n")
	b.WriteString("[Service]\nType=oneshot\n")
	b.WriteString("ExecStart=" + strings.Join(args, " ") + "\n")
	if spec.PATH != "" {
		b.WriteString("Environment=\"PATH=" + strings.ReplaceAll(spec.PATH, `"`, `\"`) + "\"\n")
	}
	b.WriteString("Nice=10\nIOSchedulingClass=idle\n")
	return b.String()
}

// RenderSystemdTimer returns the systemd user timer unit content.
func RenderSystemdTimer(spec Spec) string {
	secs := max(300, int(spec.Interval.Seconds()))
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=Run metla sweep periodically\n\n")
	b.WriteString("[Timer]\nOnBootSec=10min\n")
	fmt.Fprintf(&b, "OnUnitActiveSec=%ds\n", secs)
	b.WriteString("RandomizedDelaySec=5min\nPersistent=true\n\n")
	b.WriteString("[Install]\nWantedBy=timers.target\n")
	return b.String()
}

func quoteSystemd(s string) string {
	if strings.ContainsAny(s, " \t\"'\\") {
		return strconv.Quote(s)
	}
	return s
}

// LaunchdPlistPath returns ~/Library/LaunchAgents/dev.metla.sweep.plist.
func LaunchdPlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", LaunchdLabel+".plist"), nil
}

// SystemdPaths returns the service and timer unit paths under ~/.config/systemd/user.
func SystemdPaths() (servicePath, timerPath string, err error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", "", herr
		}
		base = filepath.Join(home, ".config")
	}
	dir := filepath.Join(base, "systemd", "user")
	return filepath.Join(dir, SystemdUnit+".service"), filepath.Join(dir, SystemdUnit+".timer"), nil
}

// IsNixManaged reports whether path is a symlink pointing into /nix/store.
func IsNixManaged(path string) bool {
	target, err := os.Readlink(path)
	if err != nil {
		return false
	}
	return strings.HasPrefix(target, "/nix/store/")
}

// Install writes and activates the OS schedule for the current platform.
func Install(ctx context.Context, spec Spec, force bool) (string, error) {
	switch runtime.GOOS {
	case osDarwin:
		return installLaunchd(ctx, spec, force)
	case osLinux:
		return installSystemd(ctx, spec, force)
	default:
		return "", fmt.Errorf("schedule install is supported on macOS (launchd) and Linux (systemd), not %s", runtime.GOOS)
	}
}

func installLaunchd(ctx context.Context, spec Spec, force bool) (string, error) {
	plistPath, err := LaunchdPlistPath()
	if err != nil {
		return "", err
	}
	if IsNixManaged(plistPath) && !force {
		return "", fmt.Errorf("%s is managed by Nix/Home Manager; configure programs.metla.schedule instead (or pass --force)", plistPath)
	}
	if spec.LogDir != "" {
		if err := os.MkdirAll(spec.LogDir, 0o755); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return "", err
	}
	if IsNixManaged(plistPath) {
		_ = os.Remove(plistPath)
	}
	if err := os.WriteFile(plistPath, []byte(RenderLaunchdPlist(spec)), 0o644); err != nil {
		return "", err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	// Unload any previous instance before bootstrapping the updated plist.
	_ = exec.CommandContext(ctx, "launchctl", "bootout", domain, plistPath).Run()
	if out, err := exec.CommandContext(ctx, "launchctl", "bootstrap", domain, plistPath).CombinedOutput(); err != nil {
		return plistPath, fmt.Errorf("launchctl bootstrap: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return plistPath, nil
}

func installSystemd(ctx context.Context, spec Spec, force bool) (string, error) {
	svcPath, timerPath, err := SystemdPaths()
	if err != nil {
		return "", err
	}
	if (IsNixManaged(svcPath) || IsNixManaged(timerPath)) && !force {
		return "", fmt.Errorf("%s is managed by Nix/Home Manager; configure programs.metla.schedule instead (or pass --force)", timerPath)
	}
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(svcPath, []byte(RenderSystemdService(spec)), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(timerPath, []byte(RenderSystemdTimer(spec)), 0o644); err != nil {
		return "", err
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
		return timerPath, fmt.Errorf("systemctl daemon-reload: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "--user", "enable", "--now", SystemdUnit+".timer").CombinedOutput(); err != nil {
		return timerPath, fmt.Errorf("systemctl enable: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return timerPath, nil
}

// Uninstall disables and removes the OS schedule.
func Uninstall(ctx context.Context, force bool) (string, error) {
	switch runtime.GOOS {
	case osDarwin:
		plistPath, err := LaunchdPlistPath()
		if err != nil {
			return "", err
		}
		if IsNixManaged(plistPath) && !force {
			return "", fmt.Errorf("%s is managed by Nix/Home Manager; disable programs.metla.schedule instead", plistPath)
		}
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		_ = exec.CommandContext(ctx, "launchctl", "bootout", domain, plistPath).Run()
		if err := os.Remove(plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return plistPath, err
		}
		return plistPath, nil
	case osLinux:
		svcPath, timerPath, err := SystemdPaths()
		if err != nil {
			return "", err
		}
		if (IsNixManaged(svcPath) || IsNixManaged(timerPath)) && !force {
			return "", fmt.Errorf("%s is managed by Nix/Home Manager; disable programs.metla.schedule instead", timerPath)
		}
		_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", SystemdUnit+".timer").Run()
		_ = os.Remove(timerPath)
		_ = os.Remove(svcPath)
		_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		return timerPath, nil
	default:
		return "", fmt.Errorf("schedule uninstall is not supported on %s", runtime.GOOS)
	}
}

// Status inspects the current platform schedule and last sweep state.
func Status(ctx context.Context, stateDir string) (Info, error) {
	logDir, _ := config.LogDir()
	st := sweep.LoadState(stateDir)
	info := Info{
		LogPath:   filepath.Join(logDir, "sweep.log"),
		LastSweep: st,
		Last24h:   st.Recent(time.Now()),
	}
	switch runtime.GOOS {
	case osDarwin:
		info.Backend = "launchd"
		p, err := LaunchdPlistPath()
		if err != nil {
			return info, err
		}
		info.Path = p
		if _, err := os.Lstat(p); err == nil {
			info.Installed = true
			info.NixManaged = IsNixManaged(p)
		}
		target := fmt.Sprintf("gui/%d/%s", os.Getuid(), LaunchdLabel)
		info.Loaded = exec.CommandContext(ctx, "launchctl", "print", target).Run() == nil
	case osLinux:
		info.Backend = "systemd"
		_, timerPath, err := SystemdPaths()
		if err != nil {
			return info, err
		}
		info.Path = timerPath
		if _, err := os.Lstat(timerPath); err == nil {
			info.Installed = true
			info.NixManaged = IsNixManaged(timerPath)
		}
		info.Loaded = exec.CommandContext(ctx, "systemctl", "--user", "is-active", "--quiet", SystemdUnit+".timer").Run() == nil
	default:
		info.Backend = runtime.GOOS
	}
	return info, nil
}
