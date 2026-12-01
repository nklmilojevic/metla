package clean

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/metla/internal/scan"
)

const cargoTag = "Signature: 8a477f597d28d172789f06886806bc55\n# This file is a cache directory tag created by cargo.\n"

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFindProjectKinds(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "org", "repo")

	// 1. Standard Cargo project inside worktree.
	writeFile(t, filepath.Join(wt, "Cargo.toml"), "[workspace]\n")
	writeFile(t, filepath.Join(wt, "target", "CACHEDIR.TAG"), cargoTag)
	writeFile(t, filepath.Join(wt, "target", "debug", "big"), strings.Repeat("x", 64<<10))

	// 2. Standalone hidden Cargo target dir outside any worktree (like thurm-wt/.target-stack2).
	standalone := filepath.Join(root, "org", "repo-wt", ".target-stack2")
	writeFile(t, filepath.Join(standalone, "CACHEDIR.TAG"), cargoTag)
	writeFile(t, filepath.Join(standalone, "debug", "deps", "a.rlib"), strings.Repeat("y", 32<<10))

	// 3. Non-cargo target dir must be ignored.
	writeFile(t, filepath.Join(wt, "web", "Cargo.toml"), "[package]\n")
	writeFile(t, filepath.Join(wt, "web", "target", "out.js"), "x")

	// 4. SwiftPM .build and .build-check next to Package.swift.
	swiftDir := filepath.Join(wt, "macos")
	writeFile(t, filepath.Join(swiftDir, "Package.swift"), "// swift-tools-version: 6.0\n")
	writeFile(t, filepath.Join(swiftDir, ".build", "workspace-state.json"), "{}")
	writeFile(t, filepath.Join(swiftDir, ".build-check", "build.db"), "db")
	// Bogus .build-not-swift without markers must be ignored.
	writeFile(t, filepath.Join(swiftDir, ".build-notes", "readme.txt"), "hi")

	// 5. Project-local Xcode DerivedData vs plain build/ folder.
	iosDir := filepath.Join(root, "org", "app-ios")
	writeFile(t, filepath.Join(iosDir, "project.yml"), "name: App\n")
	writeFile(t, filepath.Join(iosDir, "build", "Build", "Intermediates.noindex", "x"), "1")
	plainBuild := filepath.Join(root, "org", "plain")
	writeFile(t, filepath.Join(plainBuild, "project.yml"), "name: Plain\n")
	writeFile(t, filepath.Join(plainBuild, "build", "script.sh"), "echo hi\n")

	// 6. Node, Zig, Python caches.
	nodeDir := filepath.Join(root, "org", "webapp")
	writeFile(t, filepath.Join(nodeDir, "package.json"), "{}")
	writeFile(t, filepath.Join(nodeDir, ".next", "cache", "x"), "1")
	writeFile(t, filepath.Join(nodeDir, "node_modules", ".cache", "y"), "1")

	zigDir := filepath.Join(root, "org", "zapp")
	writeFile(t, filepath.Join(zigDir, "build.zig"), "")
	writeFile(t, filepath.Join(zigDir, ".zig-cache", "z"), "1")

	pyDir := filepath.Join(root, "org", "pyapp")
	writeFile(t, filepath.Join(pyDir, "pyproject.toml"), "")
	writeFile(t, filepath.Join(pyDir, ".pytest_cache", "README.md"), "pytest")
	writeFile(t, filepath.Join(pyDir, ".ruff_cache", "CACHEDIR.TAG"), "Signature: 8a477f597d28d172789f06886806bc55\n")

	busyFn := func(dir string) []scan.Proc {
		if dir == swiftDir {
			return []scan.Proc{{PID: 1, Command: "sourcekit-lsp"}, {PID: 2, Command: "swift-build"}}
		}
		return nil
	}

	got := Find(context.Background(), FindOptions{
		Roots:     []string{root},
		MaxDepth:  3,
		Worktrees: []Worktree{{Repo: "repo", Path: wt}, {Repo: "repo", Path: wt}},
		Busy:      busyFn,
		Now:       time.Now(),
	})

	byPath := map[string]Target{}
	for _, item := range got {
		byPath[canonicalPath(item.TargetDir)] = item
	}

	wantPaths := map[string]Kind{
		canonicalPath(filepath.Join(wt, "target")):                      KindCargo,
		canonicalPath(standalone):                                       KindCargo,
		canonicalPath(filepath.Join(swiftDir, ".build")):                KindSwift,
		canonicalPath(filepath.Join(swiftDir, ".build-check")):          KindSwift,
		canonicalPath(filepath.Join(iosDir, "build")):                   KindXcode,
		canonicalPath(filepath.Join(nodeDir, ".next")):                  KindNode,
		canonicalPath(filepath.Join(nodeDir, "node_modules", ".cache")): KindNode,
		canonicalPath(filepath.Join(zigDir, ".zig-cache")):              KindZig,
		canonicalPath(filepath.Join(pyDir, ".pytest_cache")):            KindPython,
		canonicalPath(filepath.Join(pyDir, ".ruff_cache")):              KindPython,
	}
	if len(byPath) != len(wantPaths) {
		t.Fatalf("found %d targets, want %d:\ngot:  %+v", len(byPath), len(wantPaths), got)
	}
	for p, k := range wantPaths {
		item, ok := byPath[p]
		if !ok {
			t.Errorf("missing expected target %s (%s)", p, k)
			continue
		}
		if item.Kind != k {
			t.Errorf("target %s kind = %s, want %s", p, item.Kind, k)
		}
	}

	// Verify busy ignored sourcekit-lsp and kept swift-build.
	swiftItem := byPath[canonicalPath(filepath.Join(swiftDir, ".build"))]
	if len(swiftItem.Busy) != 1 || swiftItem.Busy[0].Command != "swift-build" {
		t.Errorf("swift busy = %+v, want only swift-build", swiftItem.Busy)
	}

	// Standalone Cargo target should be removable directly without calling cargo.
	t.Setenv("PATH", t.TempDir())
	standaloneItem := byPath[canonicalPath(standalone)]
	if _, err := Run(context.Background(), standaloneItem, CleanOptions{}); err != nil {
		t.Fatalf("Run(standalone cargo): %v", err)
	}
	if exists(standalone) {
		t.Errorf("standalone cargo target %s still exists after Run", standalone)
	}
}

func TestCleanCargoManifestStripsCargoTargetDir(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	writeFile(t, filepath.Join(bin, "cargo"),
		"#!/bin/sh\necho \"AUTO=$RUSTUP_AUTO_INSTALL DIR=$CARGO_TARGET_DIR ARGS=$*\" > "+log+"\n")
	if err := os.Chmod(filepath.Join(bin, "cargo"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CARGO_TARGET_DIR", "/tmp/should-not-leak")

	dir := t.TempDir()
	if err := cleanCargoManifest(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "AUTO=0 DIR= ARGS=clean --offline --manifest-path " + filepath.Join(dir, "Cargo.toml") + "\n"
	if string(b) != want {
		t.Errorf("cargo ran with %q, want %q", b, want)
	}
}

func TestRemoveVerifiedDirRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	writeFile(t, filepath.Join(realDir, "CACHEDIR.TAG"), cargoTag)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	if err := removeVerifiedDir(link, madeByCargo); err == nil {
		t.Fatal("removeVerifiedDir succeeded on a symlink")
	}
	if !exists(realDir) {
		t.Fatal("symlink target was removed")
	}
}

func TestGlobalXcodeDerivedWorkspaceBusy(t *testing.T) {
	dd := t.TempDir()
	proj := filepath.Join(dd, "App-abcdef")
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>WorkspacePath</key><string>/Users/test/dev/app/App.xcodeproj</string>
</dict></plist>`
	writeFile(t, filepath.Join(proj, "info.plist"), plist)

	busyFn := func(p string) []scan.Proc {
		if p == "/Users/test/dev/app/App.xcodeproj" {
			return []scan.Proc{{PID: 99, Command: "xcodebuild"}}
		}
		return nil
	}
	got := findGlobalXcodeDerivedIn(dd, busyFn)
	if len(got) != 1 || len(got[0].Busy) != 1 || got[0].Busy[0].PID != 99 {
		t.Fatalf("got = %+v, want 1 target busy with xcodebuild pid 99", got)
	}
}

func TestSelectSimulatorTargets(t *testing.T) {
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	rtJSON := []byte(`{
		"NEW-27-2": {
			"identifier": "NEW-27-2", "build": "24B8117", "version": "27.2",
			"platformIdentifier": "com.apple.platform.iphonesimulator",
			"runtimeIdentifier": "com.apple.CoreSimulator.SimRuntime.iOS-27-2",
			"state": "Ready", "deletable": true, "sizeBytes": 8315434484,
			"lastUsedAt": "2026-12-01T13:30:00Z"
		},
		"OLD-DUP-27-2": {
			"identifier": "OLD-DUP-27-2", "build": "24B91016s", "version": "27.2",
			"platformIdentifier": "com.apple.platform.iphonesimulator",
			"runtimeIdentifier": "com.apple.CoreSimulator.SimRuntime.iOS-27-2",
			"state": "Ready", "deletable": true, "sizeBytes": 8400000000,
			"lastUsedAt": "2026-11-26T18:00:00Z"
		},
		"OLD-26-0": {
			"identifier": "OLD-26-0", "build": "23A100", "version": "26.0",
			"platformIdentifier": "com.apple.platform.iphonesimulator",
			"runtimeIdentifier": "com.apple.CoreSimulator.SimRuntime.iOS-26-0",
			"state": "Ready", "deletable": true, "sizeBytes": 7000000000,
			"lastUsedAt": "2026-10-01T12:00:00Z"
		},
		"SOLE-WATCH": {
			"identifier": "SOLE-WATCH", "build": "23S100", "version": "12.0",
			"platformIdentifier": "com.apple.platform.watchsimulator",
			"runtimeIdentifier": "com.apple.CoreSimulator.SimRuntime.watchOS-12-0",
			"state": "Ready", "deletable": true, "sizeBytes": 4000000000,
			"lastUsedAt": "2026-09-01T12:00:00Z"
		}
	}`)
	bootedJSON := []byte(`{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-2":[{"udid":"U1","state":"Booted"}]}}`)
	unavailJSON := []byte(`{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-25-0":[{"udid":"U2","isAvailable":false,"dataPathSize":10485760}]}}`)

	var deleted []string
	runSim := func(_ context.Context, args ...string) error {
		deleted = append(deleted, strings.Join(args, " "))
		return nil
	}

	// Without --older-than: only the duplicate OLD-DUP-27-2 and unavailable devices are selected.
	got := selectSimulatorTargets(rtJSON, bootedJSON, unavailJSON, 0, now, runSim)
	ids := map[string]bool{}
	for _, x := range got {
		ids[x.TargetDir] = true
	}
	if !ids["OLD-DUP-27-2"] || !ids["unavailable-devices"] || ids["NEW-27-2"] || ids["OLD-26-0"] || ids["SOLE-WATCH"] {
		t.Fatalf("without minAge: got ids %v, want OLD-DUP-27-2 and unavailable-devices only", ids)
	}

	// With --older-than 30d: OLD-26-0 is also eligible (because NEW-27-2 remains),
	// while SOLE-WATCH is STILL kept because it is the only watchOS runtime.
	got = selectSimulatorTargets(rtJSON, bootedJSON, nil, 30*24*time.Hour, now, runSim)
	ids = map[string]bool{}
	for _, x := range got {
		ids[x.TargetDir] = true
		if _, err := Run(context.Background(), x, CleanOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if !ids["OLD-DUP-27-2"] || !ids["OLD-26-0"] || ids["NEW-27-2"] || ids["SOLE-WATCH"] {
		t.Fatalf("with 30d minAge: got ids %v, want OLD-DUP-27-2 and OLD-26-0 only", ids)
	}
	if len(deleted) != 2 {
		t.Errorf("deleted commands = %v, want 2", deleted)
	}
}

func TestSystemToolCleaners(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	mkStub := func(name, body string) {
		t.Helper()
		p := filepath.Join(bin, name)
		writeFile(t, p, "#!/bin/sh\n"+body+"\n")
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	kacheDir := t.TempDir()
	goDir := t.TempDir()
	brewDir := t.TempDir()
	npmDir := t.TempDir()
	writeFile(t, filepath.Join(kacheDir, "a"), strings.Repeat("x", 8<<10))
	writeFile(t, filepath.Join(goDir, "b"), strings.Repeat("x", 8<<10))
	writeFile(t, filepath.Join(brewDir, "c"), strings.Repeat("x", 8<<10))
	writeFile(t, filepath.Join(npmDir, "d"), strings.Repeat("x", 8<<10))

	mkStub("kache", `echo "kache $*" >> `+log)
	mkStub("go", `if [ "$1" = "env" ]; then echo "`+goDir+`"; else echo "go $*" >> `+log+`; fi`)
	mkStub("brew", `if [ "$1" = "--cache" ]; then echo "`+brewDir+`"; else echo "brew $*" >> `+log+`; fi`)
	mkStub("npm", `echo "npm $*" >> `+log)
	mkStub("nix-store", `if [ "$1" = "--gc" ]; then echo "/nix/store/aaa"; elif [ "$1" = "--query" ]; then echo "10485760"; fi`)
	mkStub("nix-collect-garbage", `echo "nix-gc $*" >> `+log+`; echo "1 store paths deleted, 10.0 MiB freed"`)

	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("KACHE_DIR", kacheDir)
	t.Setenv("GOCACHE", goDir)
	t.Setenv("HOMEBREW_CACHE", brewDir)
	t.Setenv("npm_config_cache", npmDir)

	targets := Find(context.Background(), FindOptions{
		Kinds: map[Kind]bool{
			KindKache: true, KindGo: true, KindHomebrew: true, KindNix: true, KindNPM: true,
		},
		Now: time.Now(),
	})
	if len(targets) != 5 {
		t.Fatalf("found %d system targets, want 5: %+v", len(targets), targets)
	}
	for _, target := range targets {
		freed, err := Run(context.Background(), target, CleanOptions{OlderThan: 48 * time.Hour})
		if err != nil {
			t.Errorf("Run(%s): %v", target.Kind, err)
		}
		if target.Kind == KindNix && freed != 10*1024 {
			t.Errorf("nix freed = %d KB, want %d", freed, 10*1024)
		}
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	s := string(calls)
	for _, want := range []string{
		"kache gc --max-age 2d",
		"go clean -cache",
		"brew cleanup --prune=2 -s",
		"nix-gc --delete-older-than 2d",
		"npm cache clean --force",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing call %q in:\n%s", want, s)
		}
	}
}

func TestParseNixFreedKB(t *testing.T) {
	for in, want := range map[string]int64{
		"1759 store paths deleted, 11.8 GiB freed": 12373196,
		"10 store paths deleted, 512.0 MiB freed":  524288,
		"1 store paths deleted, 64 KiB freed":      64,
		"nothing here":                             0,
	} {
		if got := parseNixFreedKB(in); got != want {
			t.Errorf("parseNixFreedKB(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestFileLockAndFreeBytes(t *testing.T) {
	dir := t.TempDir()
	free, err := FreeBytes(dir)
	if err != nil || free == 0 {
		t.Fatalf("FreeBytes = %d, %v", free, err)
	}
	lockPath := filepath.Join(dir, "sub", "sweep.lock")
	l1, err := TryLock(lockPath)
	if err != nil {
		t.Fatalf("TryLock first: %v", err)
	}
	defer l1.Release()
	if _, err := TryLock(lockPath); err != ErrAlreadyLocked {
		t.Fatalf("TryLock while held = %v, want ErrAlreadyLocked", err)
	}
	l1.Release()
	l2, err := TryLock(lockPath)
	if err != nil {
		t.Fatalf("TryLock after release: %v", err)
	}
	l2.Release()
}
