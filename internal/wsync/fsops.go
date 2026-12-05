package wsync

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Endpoint is one side of a synced folder: this computer (Local) or a machine (Remote, through
// its agent). Paths are absolute on that side unless a root is given.
type Endpoint interface {
	Name() string
	Info(ctx context.Context) (home, goos string, err error)
	Scan(ctx context.Context, root string) ([]Entry, error)
	Stat(ctx context.Context, root string, rels []string) ([]Entry, error)
	Read(ctx context.Context, p string, off, n int64) ([]byte, error)
	ReadMany(ctx context.Context, ps []string) ([]FileData, error)
	Put(ctx context.Context, p string, off int64, data []byte, final *Meta) error
	PutMany(ctx context.Context, files []FileData) error
	// Append adds data (whole lines) to the end of a file. at, when not negative, is how long the
	// caller saw the file: lines already there (put there first by another pair of the same
	// folder, from another machine) aren't added again. before is where data starts in the file.
	Append(ctx context.Context, p string, at int64, data []byte) (before int64, after Entry, err error)
	Remove(ctx context.Context, root, p string) error
	Symlink(ctx context.Context, p, target string) error
	Hash(ctx context.Context, p string, tr *Translate) (string, error)
	Lines(ctx context.Context, p string, k int64, tr *Translate) (LineInfo, error)
	Exec(ctx context.Context, dir string, args []string, stdin []byte, stdinFile, stdoutFile string) ([]byte, int, error)
	CleanTracked(ctx context.Context, wt string) ([]Blob, error)
	Materialize(ctx context.Context, repo, wt string, blobs []Blob) (int, error)
	ConvDirs(ctx context.Context, prefix, folder string) ([]string, error)
	Watch(ctx context.Context, roots []string) (<-chan []string, error)
	Close() error
}

// Local is this computer as an Endpoint (and what the agent does on a machine). Home, when
// set, stands in for the home folder (tests).
type Local struct{ Home string }

func (Local) Name() string { return "this computer" }
func (Local) Close() error { return nil }

func (l Local) home() (string, error) {
	if l.Home != "" {
		return l.Home, nil
	}
	return os.UserHomeDir()
}

func (l Local) Info(context.Context) (string, string, error) {
	h, err := l.home()
	return h, runtime.GOOS, err
}

func modeOf(fi fs.FileInfo) uint32 { return uint32(fi.Mode().Perm()) }

func entryOf(rel string, fi fs.FileInfo, abs string) Entry {
	e := Entry{Path: rel, Size: fi.Size(), Mtime: fi.ModTime().UnixNano(), Mode: modeOf(fi)}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		e.Kind = KLink
		e.Size = 0
		e.Link, _ = os.Readlink(abs)
	case fi.IsDir():
		e.Kind = KDir
		e.Size = 0
	case fi.Mode().IsRegular():
		e.Kind = KFile
	}
	return e
}

// Scan lists the files and symlinks under root that are synced. A missing root lists nothing.
func (Local) Scan(ctx context.Context, root string) ([]Entry, error) {
	var out []Entry
	var mu sync.Mutex
	if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	// Folders are read side by side: a big tree on a network disk is mostly waiting.
	jobs := make(chan string, 1<<16)
	var pending sync.WaitGroup
	var firstErr error
	work := func() {
		for rel := range jobs {
			if ctx.Err() == nil {
				abs := filepath.Join(root, filepath.FromSlash(rel))
				ents, err := os.ReadDir(abs)
				if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
				var local []Entry
				for _, d := range ents {
					r := d.Name()
					if rel != "" {
						r = rel + "/" + r
					}
					if d.IsDir() {
						if !SkippedDir(r) {
							pending.Add(1)
							select {
							case jobs <- r:
							default:
								// The queue is full: read it here instead.
								go func(r string) { jobs <- r }(r)
							}
						}
						continue
					}
					if Skipped(r) {
						continue
					}
					fi, err := d.Info()
					if err != nil {
						continue
					}
					e := entryOf(r, fi, filepath.Join(abs, d.Name()))
					if e.Kind == KFile || e.Kind == KLink {
						local = append(local, e)
					}
				}
				mu.Lock()
				out = append(out, local...)
				mu.Unlock()
			}
			pending.Done()
		}
	}
	n := 8
	for i := 0; i < n; i++ {
		go work()
	}
	pending.Add(1)
	jobs <- ""
	pending.Wait()
	close(jobs)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, firstErr
}

// Stat looks at paths under root; Kind 0 for what isn't there.
func (Local) Stat(_ context.Context, root string, rels []string) ([]Entry, error) {
	out := make([]Entry, len(rels))
	for i, rel := range rels {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		fi, err := os.Lstat(abs)
		if err != nil {
			out[i] = Entry{Path: rel}
			continue
		}
		out[i] = entryOf(rel, fi, abs)
	}
	return out, nil
}

func (Local) Read(_ context.Context, p string, off, n int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	k, err := f.ReadAt(buf, off)
	if err == io.EOF {
		err = nil
	}
	return buf[:k], err
}

// gitlinkMode marks a submodule in CleanTracked's list: Materialize makes its folder.
const gitlinkMode = 0o160000

// smallFile is the size up to which files go many at a time (ReadMany, PutMany).
const smallFile = 1 << 20

func (l Local) ReadMany(_ context.Context, ps []string) ([]FileData, error) {
	out := make([]FileData, 0, len(ps))
	for _, p := range ps {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			out = append(out, FileData{Path: p, Meta: Meta{Mtime: -1}}) // gone, or not a file now
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			out = append(out, FileData{Path: p, Meta: Meta{Mtime: -1}})
			continue
		}
		out = append(out, FileData{Path: p, Data: b, Meta: Meta{Mode: modeOf(fi), Mtime: fi.ModTime().UnixNano()}})
	}
	return out, nil
}

// finish gives a written file its mode and time and puts it in place.
func finish(tmp, p string, m Meta) error {
	if m.Mode != 0 {
		if err := os.Chmod(tmp, fs.FileMode(m.Mode)&0o7777); err != nil {
			return err
		}
	}
	t := time.Unix(0, m.Mtime)
	if err := os.Chtimes(tmp, t, t); err != nil {
		return err
	}
	if fi, err := os.Lstat(p); err == nil && fi.IsDir() {
		// A folder is where the file goes: what was in it was removed on the other side.
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	return os.Rename(tmp, p)
}

func (Local) Put(_ context.Context, p string, off int64, data []byte, final *Meta) error {
	tmp := p + partSuffix
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	flags := os.O_WRONLY | os.O_CREATE
	if off == 0 {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(tmp, flags, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(data, off); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if final == nil {
		return nil
	}
	return finish(tmp, p, *final)
}

func (l Local) PutMany(ctx context.Context, files []FileData) error {
	for _, f := range files {
		m := f.Meta
		if err := l.Put(ctx, f.Path, 0, f.Data, &m); err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	return nil
}

// Append adds to the end of a file (made if missing), in place: a process writing to it keeps
// its file. It says where data starts in the file, and what the file is after.
//
// Appends to a file are one at a time, here (a lock per path) and across processes (flock on
// the file: the app and `sky ws run` may keep different pairs of the same folder). Two pairs of
// a folder with two machines both bring the lines that reached both machines: when the file
// already has them where the caller saw it end (at), or ends with them, they aren't added again.
func (Local) Append(_ context.Context, p string, at int64, data []byte) (int64, Entry, error) {
	defer lockPath(p)()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return 0, Entry{}, err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return 0, Entry{}, err
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return 0, Entry{}, err
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, Entry{}, err
	}
	before := fi.Size()
	if at >= 0 && before > at && len(data) > 0 {
		if start, rest, ok := alreadyThere(f, before, at, data); ok {
			before, data = start, rest
		}
	}
	if len(data) > 0 {
		if _, err := f.Write(data); err != nil {
			return before, Entry{}, err
		}
	}
	if err := f.Close(); err != nil {
		return before, Entry{}, err
	}
	fi, err = os.Lstat(p)
	if err != nil {
		return before, Entry{}, err
	}
	return before, entryOf("", fi, p), nil
}

// alreadyThere looks for lines (data) in a file of size bytes that the caller saw end at at:
// another writer put them, or their start, there first (then only the rest is still to go), or
// the file ends with them. It says where they start and what is left to write.
func alreadyThere(f *os.File, size, at int64, data []byte) (int64, []byte, bool) {
	n := int64(len(data))
	k := min(size-at, n)
	buf := make([]byte, k)
	if _, err := f.ReadAt(buf, at); err == nil && bytes.Equal(buf, data[:k]) && (k == n || data[k-1] == '\n') {
		return at, data[k:], true
	}
	// In what was added since the caller looked, as whole lines (what comes before ends a line).
	if start := size - n; start > at {
		end := make([]byte, n+1)
		if _, err := f.ReadAt(end, start-1); err == nil && end[0] == '\n' && bytes.Equal(end[1:], data) {
			return start, nil, true
		}
	}
	return 0, data, false
}

// appendLocks has a lock per file appended to in this process.
var appendLocks sync.Map

// lockPath locks a file's path in this process, and gives what unlocks it.
func lockPath(p string) func() {
	v, _ := appendLocks.LoadOrStore(filepath.Clean(p), &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Remove deletes a file or symlink, then the folders it leaves empty, up to root.
func (Local) Remove(_ context.Context, root, p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	root = filepath.Clean(root)
	for d := filepath.Dir(p); len(d) > len(root) && strings.HasPrefix(d, root+string(filepath.Separator)); d = filepath.Dir(d) {
		if os.Remove(d) != nil {
			break
		}
	}
	return nil
}

func (Local) Symlink(_ context.Context, p, target string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + partSuffix
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (Local) Hash(_ context.Context, p string, tr *Translate) (string, error) {
	h := sha256.New()
	if tr == nil || tr.From == tr.To {
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
	} else {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		h.Write(tr.Apply(b))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Lines counts a log's complete lines (all of them, or the first k), with where they end and a
// hash of the last one.
func (Local) Lines(_ context.Context, p string, k int64, tr *Translate) (LineInfo, error) {
	f, err := os.Open(p)
	if err != nil {
		return LineInfo{}, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	var info LineInfo
	var last []byte
	for k < 0 || info.Lines < k {
		line, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			// A long line: gather it.
			full := append([]byte(nil), line...)
			for err == bufio.ErrBufferFull {
				line, err = r.ReadSlice('\n')
				full = append(full, line...)
			}
			line = full
		}
		if err != nil { // EOF: what's left is an unfinished line
			break
		}
		info.Lines++
		info.End += int64(len(line))
		last = append(last[:0], line...)
	}
	if info.Lines > 0 {
		s := sha256.Sum256(tr.Apply(last))
		info.Hash = hex.EncodeToString(s[:])
	}
	return info, nil
}

// Exec runs git (nothing else) in dir. stdinFile/stdoutFile, when given, are files to read the
// input from or write the output to. It says the exit code; a non-zero one is no error.
func (Local) Exec(ctx context.Context, dir string, args []string, stdin []byte, stdinFile, stdoutFile string) ([]byte, int, error) {
	if len(args) == 0 || args[0] != "git" {
		return nil, -1, errors.New("only git runs here")
	}
	c := exec.CommandContext(ctx, "git", args[1:]...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	switch {
	case stdinFile != "":
		f, err := os.Open(stdinFile)
		if err != nil {
			return nil, -1, err
		}
		defer f.Close()
		c.Stdin = f
	case stdin != nil:
		c.Stdin = bytes.NewReader(stdin)
	}
	var out bytes.Buffer
	if stdoutFile != "" {
		if err := os.MkdirAll(filepath.Dir(stdoutFile), 0o755); err != nil {
			return nil, -1, err
		}
		f, err := os.Create(stdoutFile)
		if err != nil {
			return nil, -1, err
		}
		defer f.Close()
		c.Stdout = f
	} else {
		c.Stdout = &out
	}
	err := c.Run()
	var x *exec.ExitError
	if errors.As(err, &x) {
		b := out.Bytes()
		if len(b) == 0 {
			b = stderr.Bytes()
		}
		return b, x.ExitCode(), nil
	}
	if err != nil {
		return nil, -1, err
	}
	return out.Bytes(), 0, nil
}

// CleanTracked lists the files of a worktree that are as git has them (in its index, not
// changed since): their blob, mode, size and time, to write on the other side from git.
func (l Local) CleanTracked(ctx context.Context, wt string) ([]Blob, error) {
	ls, code, err := l.Exec(ctx, wt, []string{"git", "ls-files", "-s", "-z"}, nil, "", "")
	if err != nil || code != 0 {
		return nil, fmt.Errorf("git ls-files in %s: %v %s", wt, err, firstLine(ls))
	}
	dirty, code, err := l.Exec(ctx, wt, []string{"git", "diff", "--name-only", "-z", "--no-renames"}, nil, "", "")
	if err != nil || code != 0 {
		return nil, fmt.Errorf("git diff in %s: %v %s", wt, err, firstLine(dirty))
	}
	changed := map[string]bool{}
	for _, p := range bytes.Split(dirty, []byte{0}) {
		if len(p) > 0 {
			changed[string(p)] = true
		}
	}
	var out []Blob
	for _, rec := range bytes.Split(ls, []byte{0}) {
		// "<mode> <sha> <stage>\t<path>"
		head, p, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			continue
		}
		f := strings.Fields(string(head))
		if len(f) == 3 && f[2] == "0" && f[0] == "160000" && !Skipped(string(p)) {
			// A submodule: its folder (git counts it missing without one), not its files.
			out = append(out, Blob{Path: string(p), Sha: f[1], Mode: gitlinkMode})
			continue
		}
		if len(f) != 3 || f[2] != "0" || (f[0] != "100644" && f[0] != "100755") {
			continue
		}
		rel := string(p)
		if changed[rel] || Skipped(rel) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(wt, filepath.FromSlash(rel)))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		out = append(out, Blob{Path: rel, Sha: f[1], Mode: modeOf(fi), Size: fi.Size(), Mtime: fi.ModTime().UnixNano()})
	}
	return out, nil
}

// Materialize writes files of a worktree from git's objects in repo (one `git cat-file`), with
// the mode and time given, skipping those already there with that size and time. It says how
// many it wrote.
func (l Local) Materialize(ctx context.Context, repo, wt string, blobs []Blob) (int, error) {
	c := exec.CommandContext(ctx, "git", "cat-file", "--batch")
	c.Dir = repo
	c.Env = append(os.Environ(), "LC_ALL=C")
	in, err := c.StdinPipe()
	if err != nil {
		return 0, err
	}
	outPipe, err := c.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := c.Start(); err != nil {
		return 0, err
	}
	defer func() { in.Close(); c.Wait() }()
	r := bufio.NewReaderSize(outPipe, 1<<20)
	w := bufio.NewWriter(in)
	// Asking and reading go side by side, so the pipes never fill up both ways.
	var todo []Blob
	for _, b := range blobs {
		abs := filepath.Join(wt, filepath.FromSlash(b.Path))
		if b.Mode == gitlinkMode {
			os.MkdirAll(abs, 0o755)
			continue
		}
		if fi, err := os.Lstat(abs); err == nil && fi.Mode().IsRegular() && fi.Size() == b.Size && fi.ModTime().UnixNano() == b.Mtime {
			continue
		}
		todo = append(todo, b)
	}
	errc := make(chan error, 1)
	go func() {
		for _, b := range todo {
			if _, err := w.WriteString(b.Sha + "\n"); err != nil {
				errc <- err
				return
			}
		}
		errc <- w.Flush()
	}()
	n := 0
	for _, b := range todo {
		head, err := r.ReadString('\n')
		if err != nil {
			return n, err
		}
		f := strings.Fields(head)
		if len(f) < 3 || f[1] != "blob" {
			continue // missing
		}
		size, _ := strconv.ParseInt(f[2], 10, 64)
		abs := filepath.Join(wt, filepath.FromSlash(b.Path))
		if size != b.Size {
			// What git has isn't what's on that side (a filter or line endings): rsync-like sending
			// does it instead.
			if _, err := r.Discard(int(size) + 1); err != nil {
				return n, err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return n, err
		}
		tmp := abs + partSuffix
		f2, err := os.Create(tmp)
		if err != nil {
			return n, err
		}
		if _, err := io.CopyN(f2, r, size); err != nil {
			f2.Close()
			return n, err
		}
		if err := f2.Close(); err != nil {
			return n, err
		}
		if _, err := r.Discard(1); err != nil {
			return n, err
		}
		if err := finish(tmp, abs, Meta{Mode: b.Mode, Mtime: b.Mtime}); err != nil {
			return n, err
		}
		n++
	}
	if err := <-errc; err != nil {
		return n, err
	}
	return n, nil
}

// ConvDirs lists the folders of Claude conversations (under ~/.claude/projects) that ran in
// folder or under it: named for it (prefix), and for one named for a folder under it, by the
// working folder its newest conversation recorded (names are lossy).
func (l Local) ConvDirs(_ context.Context, prefix, folder string) ([]string, error) {
	home, _ := l.home()
	root := filepath.Join(home, ".claude", "projects")
	ents, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, d := range ents {
		n := d.Name()
		if !d.IsDir() || (n != prefix && !strings.HasPrefix(n, prefix+"-")) {
			continue
		}
		if n == prefix {
			out = append(out, n)
			continue
		}
		if cwd := newestCwd(filepath.Join(root, n)); cwd == folder || strings.HasPrefix(cwd, folder+"/") {
			out = append(out, n)
		}
	}
	return out, nil
}

// newestCwd is the working folder recorded in the newest conversation in a folder, or "".
func newestCwd(dir string) string {
	ents, _ := os.ReadDir(dir)
	var best string
	var bestT time.Time
	for _, d := range ents {
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			continue
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().After(bestT) {
			best, bestT = d.Name(), fi.ModTime()
		}
	}
	if best == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(dir, best))
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	for i := 0; i < 50; i++ {
		line, err := r.ReadSlice('\n')
		if i := bytes.Index(line, []byte(`"cwd":"`)); i >= 0 {
			rest := line[i+7:]
			if j := bytes.IndexByte(rest, '"'); j >= 0 {
				return string(rest[:j])
			}
		}
		if err != nil && err != bufio.ErrBufferFull {
			break
		}
	}
	return ""
}

func firstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// relUnder is p relative to root (slash-separated), and whether it is under it.
func relUnder(root, p string) (string, bool) {
	root = filepath.Clean(root)
	p = filepath.Clean(p)
	if p == root {
		return "", true
	}
	if !strings.HasPrefix(p, root+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(p[len(root)+1:]), true
}

// join is root and a slash-separated relative path, on a side with "/" separators (a machine)
// or this computer's.
func join(root, rel string) string {
	if rel == "" {
		return root
	}
	if strings.Contains(root, `\`) {
		return filepath.Join(root, filepath.FromSlash(rel))
	}
	return path.Join(root, rel)
}
