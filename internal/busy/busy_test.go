package busy

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

func TestParseLsof(t *testing.T) {
	out := []byte("p10\ncfish\nfcwd\nn/w/app\np11\ncclaude\nfcwd\nn/w/app/sub\np12\ncnode\nfcwd\nn/w/app-other\np13\ncgo\nfcwd\nn/w/app\n")
	tab := build(parseLsof(out), map[int]bool{13: true})
	got := tab.In("/w/app")
	if len(got) != 1 || got[0].PID != 11 || got[0].Command != "claude" {
		t.Errorf("In(/w/app) = %+v, want only claude: shells and metla itself do not count, siblings do not match", got)
	}
}

func TestUsingBuildArgs(t *testing.T) {
	psOut := []byte(
		"  42 /nix/store/x/bin/rustc --out-dir /w/wt/.target-stack2/debug/deps/foo\n" +
			"  43 /Applications/Xcode.app/Contents/Developer/usr/bin/xcodebuild -derivedDataPath /w/ios/build test\n" +
			"  44 /bin/cat /w/wt/.target-stack2/log\n" +
			"  45 /usr/bin/rustc --out-dir /w/wt/.target-stack20/debug\n",
	)
	tab := build(nil, nil)
	tab.buildProcs = filterBuildProcs(parsePS(psOut), map[int]bool{})

	got := tab.Using("/w/wt/.target-stack2")
	if len(got) != 1 || got[0].PID != 42 || got[0].Command != "rustc" {
		t.Errorf("Using(.target-stack2) = %+v, want only pid 42 rustc", got)
	}
	got = tab.Using("/w/ios/build")
	if len(got) != 1 || got[0].PID != 43 || got[0].Command != "xcodebuild" {
		t.Errorf("Using(/w/ios/build) = %+v, want only pid 43 xcodebuild", got)
	}
}

func TestIsLocked(t *testing.T) {
	if os.Getenv("METLA_TEST_HOLD_LOCK") == "1" {
		f, err := os.OpenFile(os.Getenv("METLA_TEST_LOCK_FILE"), os.O_RDWR, 0)
		if err != nil {
			os.Exit(2)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			os.Exit(3)
		}
		_, _ = os.Stdout.WriteString("locked\n")
		select {}
	}
	if runtime.GOOS == "windows" {
		t.Skip("unix locks only")
	}
	p := filepath.Join(t.TempDir(), ".cargo-lock")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if IsLocked(p) {
		t.Fatal("unlocked file reported as locked")
	}
	if IsLocked(filepath.Join(t.TempDir(), "missing")) {
		t.Fatal("missing file reported as locked")
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestIsLocked$")
	cmd.Env = append(os.Environ(), "METLA_TEST_HOLD_LOCK=1", "METLA_TEST_LOCK_FILE="+p)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	buf := make([]byte, 16)
	if _, err := stdout.Read(buf); err != nil {
		t.Fatalf("helper failed to acquire lock: %v", err)
	}
	if !IsLocked(p) {
		t.Errorf("IsLocked(%s) = false while subprocess holds flock", p)
	}
}

// A real process sitting in a directory shows up in a real snapshot.
func TestSnapshot(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "30")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if _, err := exec.LookPath("lsof"); err != nil && !exists("/proc") {
		t.Skip("neither lsof nor /proc")
	}
	for _, p := range Snapshot().In(dir) {
		if p.PID == cmd.Process.Pid {
			return
		}
	}
	t.Errorf("sleep (pid %d) not found in %s", cmd.Process.Pid, dir)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }
