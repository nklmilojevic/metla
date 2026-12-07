package clean

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklmilojevic/metla/internal/busy"
	"github.com/nklmilojevic/metla/internal/scan"
)

// worktreeMaxDepth is how far below a worktree root a project manifest can be.
const worktreeMaxDepth = 2

// editors are language servers sitting in a workspace without building in it.
// Cleaning under them only makes them re-index, so they do not mark a target busy.
var editors = map[string]bool{
	"rust-analyzer":                true,
	"rust-analyzer-proc-macro-srv": true,
	"sourcekit-lsp":                true,
	"clangd":                       true,
	"gopls":                        true,
	"pyright":                      true,
	"pyright-langserver":           true,
	"typescript-language-server":   true,
	"vtsls":                        true,
	"zls":                          true,
}

// walkSkipDirs are directory names never descended into when searching for
// project build artifacts.
var walkSkipDirs = map[string]bool{
	".git":         true,
	".hg":          true,
	".svn":         true,
	".direnv":      true,
	".vscode":      true,
	".idea":        true,
	".Trash":       true,
	"node_modules": true,
	"vendor":       true,
	"Pods":         true,
}

var nodeCacheNames = []string{
	".next", ".nuxt", ".svelte-kit", ".turbo", ".parcel-cache", ".astro", ".vite",
}

var xcodeLocalNames = map[string]bool{
	"build": true, "DerivedData": true, ".derived-data": true, ".build-xcode": true,
}

var pythonCacheNames = map[string]bool{
	".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true, ".tox": true,
}

func discoverProjectTargets(opts FindOptions, want map[Kind]bool) []Target {
	seen := map[string]bool{}
	var out []Target
	add := func(t Target) {
		key := canonicalPath(t.TargetDir)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, t)
	}

	// 1. Inspect every discovered git worktree (catches worktrees even if they
	// live outside configured roots, e.g. <repo>/.claude/worktrees).
	for _, w := range opts.Worktrees {
		for _, t := range walkProjectTree(w.Path, w.Repo, w.Path, worktreeMaxDepth, nil, want) {
			add(t)
		}
	}

	// 2. Shallow walk of configured roots (including hidden Cargo target dirs
	// such as ~/dev/personal/thurm-wt/.target-stack2 and non-git projects).
	rootDepth := opts.MaxDepth + 1
	if opts.MaxDepth <= 0 {
		rootDepth = 4
	}
	extraSkip := buildExtraSkip(opts.Skip)
	for _, root := range opts.Roots {
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if r, err := filepath.EvalSymlinks(abs); err == nil {
			abs = r
		}
		for _, t := range walkProjectTree(abs, "", "", rootDepth, extraSkip, want) {
			add(t)
		}
	}
	return out
}

// buildExtraSkip keeps user-specified skip dirs while allowing artifact names
// (target, build, DerivedData) to be matched before skipping descent.
func buildExtraSkip(skip []string) map[string]bool {
	m := map[string]bool{}
	for _, s := range skip {
		switch s {
		case "target", "build", "DerivedData":
			continue
		default:
			m[s] = true
		}
	}
	return m
}

func walkProjectTree(root, repo, worktree string, maxDepth int, extraSkip map[string]bool, want map[Kind]bool) []Target {
	var out []Target
	matched := map[string]bool{}
	base := pathDepth(root)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		name := d.Name()
		if path != root {
			if matched[path] || walkSkipDirs[name] || extraSkip[name] {
				return fs.SkipDir
			}
			// Standalone Cargo target dir (including hidden .target-* dirs).
			if want[KindCargo] && madeByCargo(path) {
				out = append(out, standaloneCargoTarget(repo, worktree, path))
				return fs.SkipDir
			}
			// Do not descend into unrelated hidden directories.
			if strings.HasPrefix(name, ".") {
				return fs.SkipDir
			}
		}

		found := inspectProjectDir(path, repo, worktree, want)
		for _, t := range found {
			matched[t.TargetDir] = true
		}
		out = append(out, found...)

		if pathDepth(path)-base >= maxDepth {
			return fs.SkipDir
		}
		return nil
	})
	return out
}

func inspectProjectDir(dir, repo, worktree string, want map[Kind]bool) []Target {
	var out []Target
	if want[KindCargo] {
		out = append(out, findCargoInProject(dir, repo, worktree)...)
	}
	if want[KindSwift] {
		out = append(out, findSwiftInProject(dir, repo, worktree)...)
	}
	if want[KindXcode] {
		out = append(out, findXcodeInProject(dir, repo, worktree)...)
	}
	if want[KindNode] {
		out = append(out, findNodeInProject(dir, repo, worktree)...)
	}
	if want[KindZig] {
		out = append(out, findZigInProject(dir, repo, worktree)...)
	}
	if want[KindPython] {
		out = append(out, findPythonInProject(dir, repo, worktree)...)
	}
	return out
}

func findCargoInProject(dir, repo, worktree string) []Target {
	if !exists(filepath.Join(dir, "Cargo.toml")) {
		return nil
	}
	target := filepath.Join(dir, "target")
	if !madeByCargo(target) {
		return nil
	}
	t := Target{
		Kind:      KindCargo,
		Scope:     ScopeProject,
		Repo:      repo,
		Worktree:  worktree,
		Dir:       dir,
		TargetDir: target,
	}
	t.cleanFn = func(ctx context.Context, _ CleanOptions) (int64, error) {
		return 0, cleanCargoManifest(ctx, dir)
	}
	return []Target{t}
}

func standaloneCargoTarget(repo, worktree, targetDir string) Target {
	parent := filepath.Dir(targetDir)
	if filepath.Base(targetDir) == "target" && exists(filepath.Join(parent, "Cargo.toml")) {
		return Target{
			Kind:      KindCargo,
			Scope:     ScopeProject,
			Repo:      repo,
			Worktree:  worktree,
			Dir:       parent,
			TargetDir: targetDir,
			cleanFn: func(ctx context.Context, _ CleanOptions) (int64, error) {
				return 0, cleanCargoManifest(ctx, parent)
			},
		}
	}
	return Target{
		Kind:      KindCargo,
		Scope:     ScopeProject,
		Repo:      repo,
		Worktree:  worktree,
		Dir:       targetDir,
		TargetDir: targetDir,
		Label:     "standalone cargo target",
		cleanFn: func(context.Context, CleanOptions) (int64, error) {
			return 0, removeVerifiedDir(targetDir, madeByCargo)
		},
	}
}

func findSwiftInProject(dir, repo, worktree string) []Target {
	if !exists(filepath.Join(dir, "Package.swift")) {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Target
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name != ".build" && !strings.HasPrefix(name, ".build-") {
			continue
		}
		p := filepath.Join(dir, name)
		if !isSwiftBuildDir(p) {
			continue
		}
		out = append(out, Target{
			Kind:      KindSwift,
			Scope:     ScopeProject,
			Repo:      repo,
			Worktree:  worktree,
			Dir:       dir,
			TargetDir: p,
			Label:     name,
			cleanFn: func(context.Context, CleanOptions) (int64, error) {
				return 0, removeVerifiedDir(p, isSwiftBuildDir)
			},
		})
	}
	return out
}

func findXcodeInProject(dir, repo, worktree string) []Target {
	if !hasXcodeProject(dir) {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Target
	for _, e := range entries {
		if !e.IsDir() || !xcodeLocalNames[e.Name()] {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if !isXcodeDerivedDir(p) {
			continue
		}
		out = append(out, Target{
			Kind:      KindXcode,
			Scope:     ScopeProject,
			Repo:      repo,
			Worktree:  worktree,
			Dir:       dir,
			TargetDir: p,
			Label:     e.Name(),
			cleanFn: func(context.Context, CleanOptions) (int64, error) {
				return 0, removeVerifiedDir(p, isXcodeDerivedDir)
			},
		})
	}
	return out
}

func findNodeInProject(dir, repo, worktree string) []Target {
	if !exists(filepath.Join(dir, "package.json")) {
		return nil
	}
	var out []Target
	for _, name := range nodeCacheNames {
		p := filepath.Join(dir, name)
		if !isRealDir(p) {
			continue
		}
		out = append(out, Target{
			Kind:      KindNode,
			Scope:     ScopeProject,
			Repo:      repo,
			Worktree:  worktree,
			Dir:       dir,
			TargetDir: p,
			Label:     name,
			cleanFn: func(context.Context, CleanOptions) (int64, error) {
				return 0, removeVerifiedDir(p, func(s string) bool {
					return exists(filepath.Join(dir, "package.json")) && isRealDir(s)
				})
			},
		})
	}
	nmCache := filepath.Join(dir, "node_modules", ".cache")
	if isRealDir(nmCache) {
		out = append(out, Target{
			Kind:      KindNode,
			Scope:     ScopeProject,
			Repo:      repo,
			Worktree:  worktree,
			Dir:       dir,
			TargetDir: nmCache,
			Label:     "node_modules/.cache",
			cleanFn: func(context.Context, CleanOptions) (int64, error) {
				return 0, removeVerifiedDir(nmCache, func(s string) bool {
					return exists(filepath.Join(dir, "package.json")) && isRealDir(s)
				})
			},
		})
	}
	return out
}

func findZigInProject(dir, repo, worktree string) []Target {
	if !exists(filepath.Join(dir, "build.zig")) {
		return nil
	}
	var out []Target
	for _, name := range []string{".zig-cache", "zig-cache"} {
		p := filepath.Join(dir, name)
		if !isRealDir(p) {
			continue
		}
		out = append(out, Target{
			Kind:      KindZig,
			Scope:     ScopeProject,
			Repo:      repo,
			Worktree:  worktree,
			Dir:       dir,
			TargetDir: p,
			Label:     name,
			cleanFn: func(context.Context, CleanOptions) (int64, error) {
				return 0, removeVerifiedDir(p, func(s string) bool {
					return exists(filepath.Join(dir, "build.zig")) && isRealDir(s)
				})
			},
		})
	}
	return out
}

func findPythonInProject(dir, repo, worktree string) []Target {
	hasPy := exists(filepath.Join(dir, "pyproject.toml")) ||
		exists(filepath.Join(dir, "setup.py")) ||
		exists(filepath.Join(dir, "setup.cfg"))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Target
	for _, e := range entries {
		if !e.IsDir() || !pythonCacheNames[e.Name()] {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if !isPythonCacheDir(p, hasPy) {
			continue
		}
		out = append(out, Target{
			Kind:      KindPython,
			Scope:     ScopeProject,
			Repo:      repo,
			Worktree:  worktree,
			Dir:       dir,
			TargetDir: p,
			Label:     e.Name(),
			cleanFn: func(context.Context, CleanOptions) (int64, error) {
				return 0, removeVerifiedDir(p, func(s string) bool { return isPythonCacheDir(s, hasPy) })
			},
		})
	}
	return out
}

// madeByCargo checks the CACHEDIR.TAG cargo writes into every target dir, so
// a "target" directory of some other tool is never touched.
func madeByCargo(target string) bool {
	if !isRealDir(target) {
		return false
	}
	b, err := os.ReadFile(filepath.Join(target, "CACHEDIR.TAG"))
	return err == nil && bytes.Contains(b, []byte("created by cargo"))
}

// isSwiftBuildDir verifies SwiftPM markers inside a .build* directory.
func isSwiftBuildDir(dir string) bool {
	if !isRealDir(dir) {
		return false
	}
	for _, marker := range []string{
		"workspace-state.json", "build.db", "manifest.db",
		"checkouts", "repositories", "artifacts", "debug", "release",
	} {
		if exists(filepath.Join(dir, marker)) {
			return true
		}
	}
	return false
}

func hasXcodeProject(dir string) bool {
	if exists(filepath.Join(dir, "project.yml")) {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".xcodeproj") || strings.HasSuffix(name, ".xcworkspace") {
			return true
		}
	}
	return false
}

// isXcodeDerivedDir checks unmistakable Xcode DerivedData markers so a plain
// build/ folder with source files or scripts is never touched.
func isXcodeDerivedDir(dir string) bool {
	if !isRealDir(dir) {
		return false
	}
	for _, marker := range []string{
		filepath.Join("Build", "Intermediates.noindex"),
		"ModuleCache.noindex",
		filepath.Join("Logs", "Build"),
	} {
		if exists(filepath.Join(dir, marker)) {
			return true
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "info.plist"))
	return err == nil && bytes.Contains(b, []byte("WorkspacePath"))
}

func isPythonCacheDir(dir string, hasPyProject bool) bool {
	if !isRealDir(dir) {
		return false
	}
	if exists(filepath.Join(dir, "CACHEDIR.TAG")) {
		return true
	}
	base := filepath.Base(dir)
	if base == ".pytest_cache" && exists(filepath.Join(dir, "README.md")) {
		return true
	}
	return hasPyProject
}

// cleanCargoManifest runs cargo clean in the project. It never touches the
// network, strips any ambient CARGO_TARGET_DIR so it cleans <dir>/target, and
// prevents rustup from auto-installing a toolchain.
func cleanCargoManifest(ctx context.Context, dir string) error {
	bin, err := exec.LookPath("cargo")
	if err != nil {
		return ErrNoCargo
	}
	cmd := exec.CommandContext(ctx, bin, "clean", "--offline", "--manifest-path", filepath.Join(dir, "Cargo.toml"))
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CARGO_TARGET_DIR=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "RUSTUP_AUTO_INSTALL=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return errors.New(lastLine(msg))
		}
		return err
	}
	return nil
}

// removeVerifiedDir removes dir only after confirming it is not a symlink,
// not a root or home directory, and still passes verify.
func removeVerifiedDir(dir string, verify func(string) bool) error {
	cleanPath := filepath.Clean(dir)
	if cleanPath == "" || cleanPath == "." || cleanPath == string(filepath.Separator) {
		return fmt.Errorf("refusing to remove unsafe path %q", dir)
	}
	if home, err := os.UserHomeDir(); err == nil && cleanPath == filepath.Clean(home) {
		return fmt.Errorf("refusing to remove home directory %q", dir)
	}
	if !isRealDir(cleanPath) {
		return fmt.Errorf("%s is not a regular directory", cleanPath)
	}
	if verify != nil && !verify(cleanPath) {
		return fmt.Errorf("%s failed verification before removal", cleanPath)
	}
	return os.RemoveAll(cleanPath)
}

// jsTools run dev servers and bundlers. One with its cwd in a project protects
// that project's framework caches, but a long-lived node process (an MCP
// server, an editor helper) must not pin a Rust or Swift build directory.
var jsTools = map[string]bool{
	"node": true, "bun": true, "deno": true, "esbuild": true, "turbo": true, "vite": true,
	"npm": true, "pnpm": true, "yarn": true,
}

// buildsKind reports whether command, working in a project, may be writing
// that project's artifacts of kind k.
func buildsKind(k Kind, command string) bool {
	name := filepath.Base(command)
	if jsTools[name] {
		return k == KindNode
	}
	return busy.IsBuildTool(name)
}

// checkTargetBusy finds what makes t unsafe to clean: any process working
// inside the artifact directory itself, a build tool working in the project
// or naming the artifact in its arguments, or a held build lock. Other
// processes in the project (shells, editors, agents) do not count; removing a
// rebuildable artifact under them is harmless. The npm cache is busy only
// while a package install runs.
func checkTargetBusy(t Target, busyFn func(string) []scan.Proc, installs func() []scan.Proc) []scan.Proc {
	if t.Kind == KindNPM {
		if installs == nil {
			return nil
		}
		return installs()
	}
	seen := map[int]bool{}
	for _, p := range t.Busy {
		if p.PID != 0 {
			seen[p.PID] = true
		}
	}
	var out []scan.Proc
	addProcs := func(ps []scan.Proc, keep func(scan.Proc) bool) {
		for _, p := range ps {
			if editors[p.Command] || (p.PID != 0 && seen[p.PID]) || !keep(p) {
				continue
			}
			if p.PID != 0 {
				seen[p.PID] = true
			}
			out = append(out, p)
		}
	}
	if busyFn != nil {
		if t.TargetDir != "" {
			addProcs(busyFn(t.TargetDir), func(scan.Proc) bool { return true })
		}
		if t.Dir != "" && t.Dir != t.TargetDir {
			addProcs(busyFn(t.Dir), func(p scan.Proc) bool { return buildsKind(t.Kind, p.Command) })
		}
	}
	switch t.Kind {
	case KindCargo:
		if busy.IsLocked(filepath.Join(t.TargetDir, ".cargo-lock")) {
			out = append(out, scan.Proc{Command: "cargo-lock"})
		}
	case KindSwift:
		if busy.IsLocked(filepath.Join(t.TargetDir, ".lock")) {
			out = append(out, scan.Proc{Command: "swift-lock"})
		}
	}
	return out
}

// lastBuilt returns the newest modification time up to 2 levels below dir
// (bounded to 200 entries so measurement stays fast on huge build trees).
func lastBuilt(dir string) time.Time {
	var newest time.Time
	if info, err := os.Lstat(dir); err == nil {
		newest = info.ModTime()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return newest
	}
	checked := 0
	for _, e := range entries {
		if checked >= 200 {
			break
		}
		checked++
		if info, err := e.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if !e.IsDir() {
			continue
		}
		sub, err := os.ReadDir(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		for _, se := range sub {
			if checked >= 200 {
				break
			}
			checked++
			if info, err := se.Info(); err == nil && info.ModTime().After(newest) {
				newest = info.ModTime()
			}
		}
	}
	return newest
}

func isRealDir(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir()
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func canonicalPath(p string) string {
	cleanPath := filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(cleanPath); err == nil {
		return r
	}
	return cleanPath
}

func pathDepth(p string) int {
	return strings.Count(filepath.Clean(p), string(filepath.Separator))
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}
