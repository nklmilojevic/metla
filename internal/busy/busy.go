// Package busy finds processes working inside a directory, so metla never
// removes a worktree an agent, dev server or watcher is running in.
package busy

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/nklmilojevic/metla/internal/scan"
)

// shells sitting idle in a worktree do not make it busy, or a terminal tab
// left open in a finished worktree would pin it forever.
var shells = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "fish": true, "dash": true, "ksh": true,
	"tcsh": true, "csh": true, "nu": true, "elvish": true, "xonsh": true, "pwsh": true,
	"login": true,
}

// buildTools are processes whose command-line arguments can reference an
// out-of-tree build directory (for example CARGO_TARGET_DIR or xcodebuild
// -derivedDataPath) while their cwd is elsewhere.
var buildTools = map[string]bool{
	"cargo": true, "rustc": true, "rustdoc": true, "cc": true, "c++": true,
	"clang": true, "clang++": true, "ld": true, "lld": true,
	"swift": true, "swift-build": true, "swift-frontend": true, "swiftc": true,
	"xcodebuild": true, "go": true, "zig": true, "kache": true,
	"nix": true, "nix-build": true, "node": true, "esbuild": true, "turbo": true,
}

// packageManagers write the npm download cache when they run one of
// installCommands. npx and "npm exec" are left out on purpose: they stay
// alive as the parent of long-running tools such as MCP servers, and those
// run from _npx, which `npm cache clean` does not touch.
var packageManagers = map[string]bool{"npm": true, "pnpm": true, "yarn": true, "bun": true}

var installCommands = map[string]bool{
	"install": true, "i": true, "ci": true, "add": true, "update": true, "up": true,
	"upgrade": true, "create": true, "init": true, "rebuild": true, "dedupe": true,
}

// IsBuildTool reports whether command is a compiler, linker or build driver.
func IsBuildTool(command string) bool { return buildTools[filepath.Base(command)] }

// Table maps working directories and active build arguments to processes.
type Table struct {
	cwds       map[string][]scan.Proc
	buildProcs []buildProc
	installs   []scan.Proc
}

type buildProc struct {
	proc scan.Proc
	args string
}

// Snapshot reads the process table once. It returns an empty table when
// neither /proc nor lsof is available.
func Snapshot() *Table {
	var procs []proc
	if runtime.GOOS == "linux" {
		procs = fromProc()
	} else {
		procs = fromLsof()
	}
	skip := ancestors(os.Getpid())
	t := build(procs, skip)
	ps := fromPS()
	t.buildProcs = filterBuildProcs(ps, skip)
	t.installs = filterInstalls(ps, skip)
	return t
}

type proc struct {
	pid     int
	command string
	cwd     string
}

func build(procs []proc, skip map[int]bool) *Table {
	t := &Table{cwds: map[string][]scan.Proc{}}
	for _, p := range procs {
		if skip[p.pid] || shells[filepath.Base(p.command)] || p.cwd == "" {
			continue
		}
		t.cwds[p.cwd] = append(t.cwds[p.cwd], scan.Proc{PID: p.pid, Command: p.command})
	}
	return t
}

// In returns the processes whose working directory is path or below it.
func (t *Table) In(path string) []scan.Proc {
	if t == nil {
		return nil
	}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		path = r
	}
	prefix := path + string(filepath.Separator)
	var out []scan.Proc
	for cwd, ps := range t.cwds {
		if cwd == path || strings.HasPrefix(cwd, prefix) {
			out = append(out, ps...)
		}
	}
	return out
}

// Using returns processes working inside path (via In) plus any active build
// tool whose command line references path (for example an out-of-tree
// CARGO_TARGET_DIR or xcodebuild -derivedDataPath).
func (t *Table) Using(path string) []scan.Proc {
	if t == nil {
		return nil
	}
	out := t.In(path)
	seen := make(map[int]bool, len(out))
	for _, p := range out {
		seen[p.PID] = true
	}
	resolved := path
	if r, err := filepath.EvalSymlinks(path); err == nil {
		resolved = r
	}
	for _, bp := range t.buildProcs {
		if seen[bp.proc.PID] {
			continue
		}
		if argsMentionPath(bp.args, path) || (resolved != path && argsMentionPath(bp.args, resolved)) {
			seen[bp.proc.PID] = true
			out = append(out, bp.proc)
		}
	}
	return out
}

// PackageInstalls returns running npm, pnpm, yarn or bun processes that
// install or fetch packages and so write the npm cache.
func (t *Table) PackageInstalls() []scan.Proc {
	if t == nil {
		return nil
	}
	return t.installs
}

func filterInstalls(in []buildProc, skip map[int]bool) []scan.Proc {
	var out []scan.Proc
	for _, bp := range in {
		if !skip[bp.proc.PID] && isInstall(bp.args) {
			out = append(out, bp.proc)
		}
	}
	return out
}

// isInstall finds a package manager and an install-type subcommand among the
// leading arguments, so both "npm install" (npm's process title) and
// "node /usr/local/bin/yarn add x" match.
func isInstall(args string) bool {
	fields := strings.Fields(args)
	for i := 0; i < len(fields) && i < 3; i++ {
		name := strings.TrimSuffix(filepath.Base(fields[i]), ".js")
		if !packageManagers[name] {
			continue
		}
		for _, f := range fields[i+1:] {
			if strings.HasPrefix(f, "-") {
				continue
			}
			return installCommands[f]
		}
		return name == "yarn"
	}
	return false
}

func fromPS() []buildProc {
	out, err := exec.Command("ps", "-eo", "pid=,args=").Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	return parsePS(out)
}

func parsePS(out []byte) []buildProc {
	var res []buildProc
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		pidStr, args, ok := cutField(line)
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			continue
		}
		exe, _, _ := cutField(args)
		base := filepath.Base(exe)
		res = append(res, buildProc{
			proc: scan.Proc{PID: pid, Command: base},
			args: args,
		})
	}
	return res
}

func filterBuildProcs(in []buildProc, skip map[int]bool) []buildProc {
	var out []buildProc
	for _, bp := range in {
		if skip[bp.proc.PID] || !buildTools[bp.proc.Command] {
			continue
		}
		out = append(out, bp)
	}
	return out
}

func cutField(s string) (field, rest string, ok bool) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", "", false
	}
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, "", false
	}
	return s[:i], strings.TrimLeft(s[i:], " \t"), true
}

// argsMentionPath checks whether args contains path at a plausible token/path
// boundary so /w/app does not match /w/app-other.
func argsMentionPath(args, path string) bool {
	if path == "" || args == "" {
		return false
	}
	path = filepath.Clean(path)
	off := 0
	for {
		i := strings.Index(args[off:], path)
		if i < 0 {
			return false
		}
		start := off + i
		end := start + len(path)
		leftOK := start == 0 || isLeftBoundary(args[start-1])
		rightOK := end == len(args) || isRightBoundary(args[end])
		if leftOK && rightOK {
			return true
		}
		off = start + 1
	}
}

func isLeftBoundary(b byte) bool {
	return b == ' ' || b == '\t' || b == '=' || b == ':' || b == '"' || b == '\''
}

func isRightBoundary(b byte) bool {
	return b == ' ' || b == '\t' || b == '/' || b == ':' || b == '"' || b == '\'' || b == ','
}

// fromLsof reads every process's cwd with one lsof call. lsof -F prints
// one field per line: p<pid>, c<command>, then f<fd> and n<name>.
func fromLsof() []proc {
	out, err := exec.Command("lsof", "-w", "+c", "0", "-d", "cwd", "-F", "pcn").Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	return parseLsof(out)
}

func parseLsof(out []byte) []proc {
	var procs []proc
	var cur proc
	flush := func() {
		if cur.pid != 0 && cur.cwd != "" {
			procs = append(procs, cur)
		}
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			flush()
			pid, _ := strconv.Atoi(line[1:])
			cur = proc{pid: pid}
		case 'c':
			cur.command = line[1:]
		case 'n':
			cur.cwd = line[1:]
		}
	}
	flush()
	return procs
}

func fromProc() []proc {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var procs []proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		cwd, err := os.Readlink(filepath.Join("/proc", e.Name(), "cwd"))
		if err != nil {
			continue
		}
		comm, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		procs = append(procs, proc{pid: pid, command: strings.TrimSpace(string(comm)), cwd: cwd})
	}
	return procs
}

// ancestors returns pid and its parents, so running metla from inside a
// worktree does not mark that worktree busy.
func ancestors(pid int) map[int]bool {
	seen := map[int]bool{}
	for pid > 1 && !seen[pid] {
		seen[pid] = true
		pid = parent(pid)
	}
	return seen
}

func parent(pid int) int {
	out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	ppid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return ppid
}
