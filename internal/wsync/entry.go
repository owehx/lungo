// Package wsync keeps a folder the same on this computer and on a machine, both ways, live:
// the code, its git history, and the Claude Code conversations that ran in it, so a session can
// be picked up (claude --resume) on either device at any moment.
//
// Each kind of data goes the way that suits it:
//
//   - Conversations are logs that only grow, one writer at a time: only the new lines travel,
//     appended on the other side, with the folder's path translated for that device. Two copies
//     never conflict, and a file a running Claude writes to is never replaced under it.
//   - Git objects travel as git does it: a pack of what the other side doesn't have. Refs are
//     kept the same both ways by name, a branch moving forward on either side; when both moved
//     apart, the newer wins and the other is kept as a ref (refs/sky/conflict/…), never lost.
//   - Other files (code, the rest of .git): what changed on one side goes to the other; changed
//     on both, the newer wins and the other is kept in ~/.skybuild/conflicts. Deletions go
//     across when the other side hadn't changed the file.
//   - Dependency folders and build caches (node_modules, .venv, .next…) are each device's own.
//
// The first time, a repository is cloned on the machine from its origin (fast, in the cloud),
// only what the origin doesn't have goes from here, and files git has are written there from
// git itself: a big repository on a slow upload is ready in minutes.
//
// One side is this computer (Local), the other a machine reached through a small agent
// (cmd/sky-agent) over ssh; both sides are Endpoints, with the same operations.
package wsync

import (
	"bytes"
	"path"
	"strings"
)

// Entry kinds.
const (
	KFile byte = 'f'
	KLink byte = 'l'
	KDir  byte = 'd'
)

// Entry is a file, symlink or (in watch results) folder, relative to a root.
type Entry struct {
	Path  string // slash-separated, relative to the root
	Kind  byte   // 0: not there
	Size  int64
	Mtime int64 // unix nanoseconds
	Mode  uint32
	Link  string // a symlink's target
}

// Exists says whether the entry is there.
func (e Entry) Exists() bool { return e.Kind != 0 }

// Meta is what a written file gets: its mode and time.
type Meta struct {
	Mode  uint32
	Mtime int64
}

// FileData is a whole small file, for sending many in one go.
type FileData struct {
	Path string // absolute
	Data []byte
	Meta Meta
}

// Blob is a file git has: written on the other side from git's copy, with this side's time.
type Blob struct {
	Path  string // relative to the worktree
	Sha   string
	Mode  uint32
	Size  int64
	Mtime int64
}

// LineInfo describes a log file by its lines.
type LineInfo struct {
	Lines int64  // complete lines counted
	End   int64  // byte offset after the last complete line counted
	Hash  string // sha256 of the last complete line counted (translated, if asked), "" for none
}

// Translate rewrites one path into another in what it reads (a folder's place on each device).
type Translate struct{ From, To string }

// Apply rewrites b; nil or no-op translations give b back.
func (t *Translate) Apply(b []byte) []byte {
	if t == nil || t.From == "" || t.From == t.To || !bytes.Contains(b, []byte(t.From)) {
		return b
	}
	return bytes.ReplaceAll(b, []byte(t.From), []byte(t.To))
}

// Reverse is the translation back.
func (t *Translate) Reverse() *Translate {
	if t == nil {
		return nil
	}
	return &Translate{From: t.To, To: t.From}
}

// RefOp is one change to a repository's refs ("update", "delete" or "create").
type RefOp struct {
	Verb, Ref, New, Old string
}

// SkipNames are folders left out wherever they are: what each device builds for itself.
var SkipNames = map[string]bool{
	"node_modules": true, ".venv": true, "venv": true, "__pycache__": true, ".next": true, ".turbo": true,
	".parcel-cache": true, ".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true, "DerivedData": true,
	".DS_Store": true,
}

// partSuffix marks a file being written; it is never synced.
const partSuffix = ".sky-part"

// Skipped says whether a path (relative, slash-separated) is left out of the sync. Inside a
// repository's .git, objects and refs go by git (pack and refs), lock files and caches not at all.
func Skipped(rel string) bool {
	if rel == "" {
		return false
	}
	if strings.HasSuffix(rel, partSuffix) {
		return true
	}
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		if SkipNames[p] {
			return true
		}
		if p == ".git" && i+1 < len(parts) {
			switch parts[i+1] {
			case "objects", "refs", "packed-refs", "fsmonitor--daemon", "fsmonitor--daemon.ipc", "gc.pid", "gc.log", "sky-tmp":
				return true
			}
			if strings.HasSuffix(parts[len(parts)-1], ".lock") {
				return true
			}
			// Reflogs are each side's own history (and name commits the other side may not have).
			for _, q := range parts[i+1:] {
				if q == "logs" {
					return true
				}
			}
		}
	}
	return false
}

// SkippedDir says whether a folder is left out (nothing under it is synced).
func SkippedDir(rel string) bool {
	if rel == "" {
		return false
	}
	base := path.Base(rel)
	if SkipNames[base] {
		return true
	}
	dir := path.Dir(rel)
	if path.Base(dir) == ".git" {
		switch base {
		case "objects", "refs", "fsmonitor--daemon", "sky-tmp":
			return true
		}
	}
	return Skipped(rel)
}

// gitDirOf is the repository folder (relative) whose .git a path is in, and whether it is in one.
func gitDirOf(rel string) (repo string, ok bool) {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		if p == ".git" {
			return strings.Join(parts[:i], "/"), true
		}
	}
	return "", false
}

// isWorktreeLink says whether a path is a file that points a linked worktree at its repository
// or back (absolute paths inside, to translate): a worktree's .git file, or .git/worktrees/*/gitdir.
func isWorktreeLink(rel string, e Entry) bool {
	if e.Kind != KFile {
		return false
	}
	if path.Base(rel) == ".git" {
		return true // a .git file, not a folder: a linked worktree
	}
	parts := strings.Split(rel, "/")
	n := len(parts)
	return n >= 4 && parts[n-1] == "gitdir" && parts[n-3] == "worktrees" && parts[n-4] == ".git"
}
