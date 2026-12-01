package schedule

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRenderLaunchdPlist(t *testing.T) {
	spec := Spec{
		Binary:    "/opt/homebrew/bin/metla",
		Interval:  time.Hour,
		RunAtLoad: false,
		ExtraArgs: []string{"--low-disk-gb", "40"},
		PATH:      "/opt/homebrew/bin:/usr/bin:/bin",
		LogDir:    "/Users/test/Library/Logs/metla",
	}
	out := RenderLaunchdPlist(spec)

	// Must parse cleanly as XML.
	var doc any
	if err := xml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid XML:\n%s\nerr: %v", out, err)
	}
	for _, want := range []string{
		"<string>dev.metla.sweep</string>",
		"<string>/opt/homebrew/bin/metla</string>",
		"<string>sweep</string>",
		"<string>--yes</string>",
		"<integer>3600</integer>",
		"<string>Background</string>",
		"<key>LowPriorityIO</key>",
		"<integer>10</integer>",
		"<string>/Users/test/Library/Logs/metla/sweep.log</string>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plist missing %q:\n%s", want, out)
		}
	}
}

func TestRenderSystemd(t *testing.T) {
	spec := Spec{
		Binary:   "/usr/local/bin/metla",
		Interval: 2 * time.Hour,
		PATH:     "/usr/local/bin:/usr/bin",
	}
	svc := RenderSystemdService(spec)
	if !strings.Contains(svc, "ExecStart=/usr/local/bin/metla sweep --yes") || !strings.Contains(svc, "IOSchedulingClass=idle") {
		t.Errorf("service:\n%s", svc)
	}
	timer := RenderSystemdTimer(spec)
	if !strings.Contains(timer, "OnUnitActiveSec=7200s") || !strings.Contains(timer, "Persistent=true") {
		t.Errorf("timer:\n%s", timer)
	}
}

func TestBuildPATHDeduplicates(t *testing.T) {
	got := BuildPATH("/Users/alice", "/opt/homebrew/bin:/custom/bin:/nix/store/abc-just/bin:/Users/alice/dev/app/.direnv/bin:/usr/bin")
	parts := strings.Split(got, string(os.PathListSeparator))
	seen := map[string]bool{}
	for _, p := range parts {
		if seen[p] {
			t.Errorf("duplicate PATH entry %q in %q", p, got)
		}
		seen[p] = true
	}
	for _, want := range []string{"/Users/alice/.nix-profile/bin", "/etc/profiles/per-user/alice/bin", "/opt/homebrew/bin", "/custom/bin"} {
		if !seen[want] {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	for _, forbid := range []string{"/nix/store/abc-just/bin", "/Users/alice/dev/app/.direnv/bin"} {
		if seen[forbid] {
			t.Errorf("ephemeral path %q should not be persisted in %q", forbid, got)
		}
	}
}

func TestIsNixManaged(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "regular.plist")
	if err := os.WriteFile(regular, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsNixManaged(regular) {
		t.Error("regular file reported as nix managed")
	}
	nixLink := filepath.Join(dir, "nix.plist")
	if err := os.Symlink("/nix/store/abc-metla.plist", nixLink); err != nil {
		t.Fatal(err)
	}
	if !IsNixManaged(nixLink) {
		t.Error("symlink into /nix/store not detected as nix managed")
	}
}
