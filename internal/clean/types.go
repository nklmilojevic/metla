// Package clean discovers and removes rebuildable project build artifacts and
// developer caches while skipping active builds and in-use workspaces.
package clean

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/nklmilojevic/metla/internal/scan"
)

// Kind identifies a category of build artifact or developer cache.
type Kind string

// Supported cleanup kinds.
const (
	// Project / workspace build artifacts (scanned under configured roots and worktrees).
	KindCargo  Kind = "cargo"
	KindSwift  Kind = "swift"
	KindXcode  Kind = "xcode"
	KindNode   Kind = "node"
	KindZig    Kind = "zig"
	KindPython Kind = "python"

	// System / global developer caches.
	KindXcodeDerived Kind = "xcode-derived"
	KindSimulator    Kind = "simulator"
	KindSimData      Kind = "simulator-data"
	KindKache        Kind = "kache"
	KindGo           Kind = "go"
	KindHomebrew     Kind = "homebrew"
	KindNix          Kind = "nix"
	KindNPM          Kind = "npm"
)

// Scopes for Target.Scope.
const (
	ScopeProject = "project"
	ScopeSystem  = "system"
)

// ProjectKinds lists all project-scoped artifact kinds.
var ProjectKinds = []Kind{
	KindCargo,
	KindSwift,
	KindXcode,
	KindNode,
	KindZig,
	KindPython,
}

// SystemKinds lists all global/system cache kinds.
var SystemKinds = []Kind{
	KindXcodeDerived,
	KindSimulator,
	KindSimData,
	KindKache,
	KindGo,
	KindHomebrew,
	KindNix,
	KindNPM,
}

// AllKinds lists every cleanup kind in display order.
var AllKinds = append(append([]Kind{}, ProjectKinds...), SystemKinds...)

// KindHelp describes each kind for help text and shell completions.
var KindHelp = map[Kind]string{
	KindCargo:        "Rust target/ and standalone CARGO_TARGET_DIR directories",
	KindSwift:        "SwiftPM .build and .build-* directories",
	KindXcode:        "project-local Xcode DerivedData/build directories",
	KindNode:         "JS/TS framework caches (.next, .turbo, .nuxt, .svelte-kit, .vite)",
	KindZig:          "Zig .zig-cache directories",
	KindPython:       "Python caches (.pytest_cache, .mypy_cache, .ruff_cache, .tox)",
	KindXcodeDerived: "global ~/Library/Developer/Xcode/DerivedData entries (macOS)",
	KindSimulator:    "superseded duplicate simulator runtimes and unavailable devices (macOS)",
	KindSimData:      "data of shut-down simulator devices not booted recently, erased with simctl (macOS)",
	KindKache:        "kache compiler cache",
	KindGo:           "Go build cache (go clean -cache)",
	KindHomebrew:     "Homebrew download cache (brew cleanup)",
	KindNix:          "unreferenced Nix store paths and old user generations",
	KindNPM:          "npm download cache",
}

// SimDataDefaultAge is how long a shut-down simulator device must have gone
// unbooted before its data is erased when no age is given.
const SimDataDefaultAge = 7 * 24 * time.Hour

// ValidKind reports whether k is a known cleanup kind.
func ValidKind(k Kind) bool { return slices.Contains(AllKinds, k) }

// premeasured kinds get SizeKB and LastBuilt from their discovery and have no
// directory a process could be working in.
func premeasured(k Kind) bool { return k == KindSimulator || k == KindSimData || k == KindNix }

// IsSystemKind reports whether k is a global/system cache kind.
func IsSystemKind(k Kind) bool { return slices.Contains(SystemKinds, k) }

// Worktree is a checkout to search, with the repository it belongs to.
type Worktree struct {
	Repo string
	Path string
}

// Target is one build artifact directory or developer cache that can be cleaned.
type Target struct {
	Kind       Kind        `json:"kind"`
	Scope      string      `json:"scope"`
	Repo       string      `json:"repo,omitempty"`
	Worktree   string      `json:"worktree,omitempty"`
	Dir        string      `json:"dir"`
	TargetDir  string      `json:"target_dir"`
	Label      string      `json:"label,omitempty"`
	SizeKB     int64       `json:"size_kb"`
	LastBuilt  time.Time   `json:"last_built"`
	AgeDays    int         `json:"age_days"`
	Busy       []scan.Proc `json:"busy,omitempty"`
	Blocked    string      `json:"blocked,omitempty"`
	AgeManaged bool        `json:"-"`

	cleanFn func(ctx context.Context, opts CleanOptions) (freedKB int64, err error)
}

// FindOptions controls what Find looks for.
type FindOptions struct {
	Roots      []string
	MaxDepth   int
	Skip       []string
	Worktrees  []Worktree
	Kinds      map[Kind]bool // nil/empty selects defaults based on IncludeProject / IncludeSystem
	SkipKinds  map[Kind]bool
	IncludeSys bool
	OnlySys    bool
	OlderThan  time.Duration // passed to simulator / system discovery where age determines eligibility
	Busy       func(string) []scan.Proc
	// PackageInstalls lists running package installs; they make the npm
	// cache busy. Nil means none are running.
	PackageInstalls func() []scan.Proc
	Now             time.Time
}

// CleanOptions tunes how an individual Target is cleaned.
type CleanOptions struct {
	OlderThan time.Duration
	Force     bool
}

// ErrNoCargo is returned when cargo is not on PATH for a manifest-backed clean.
var ErrNoCargo = errors.New("cargo not found on PATH")
