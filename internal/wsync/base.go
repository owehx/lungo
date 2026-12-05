package wsync

import (
	"bytes"
	"encoding/gob"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// The base is what both sides had when they last agreed, file by file: what changed since on
// one side goes to the other, and what changed on both is a conflict. Logs (conversations) keep
// how far their lines were matched on each side, and are saved often; the rest is saved now
// and then, and is safe to be a little behind (equal files are recognized again).

// Side is one side's file as last agreed.
type Side struct {
	Kind  byte
	Size  int64
	Mtime int64
	Mode  uint32
	Link  string
	Off   int64 // logs: bytes of whole lines matched with the other side
}

// Rec is a file as both sides last agreed on it.
type Rec struct{ L, R Side }

type baseData struct {
	Files map[string]Rec
	Refs  map[string]map[string]string // repository → ref → object
}

type logData struct{ Logs map[string]Rec }

// Base holds the agreed state of a pair, and saves it.
type Base struct {
	mu        sync.Mutex
	files     map[string]Rec
	logs      map[string]Rec
	refs      map[string]map[string]string
	path      string
	dirty     bool
	logsDirty bool
}

func sideOf(e Entry) Side {
	return Side{Kind: e.Kind, Size: e.Size, Mtime: e.Mtime, Mode: e.Mode, Link: e.Link}
}

func isLogKey(key string) bool {
	return strings.HasPrefix(key, "c/") && strings.HasSuffix(key, ".jsonl")
}

// LoadBase reads a pair's base (empty when there is none yet).
func LoadBase(path string) (*Base, error) {
	b := &Base{files: map[string]Rec{}, logs: map[string]Rec{}, refs: map[string]map[string]string{}, path: path}
	if path == "" {
		return b, nil
	}
	var d baseData
	if err := readGob(path+".base", &d); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var l logData
	if err := readGob(path+".logs", &l); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if d.Files != nil {
		b.files = d.Files
	}
	if d.Refs != nil {
		b.refs = d.Refs
	}
	if l.Logs != nil {
		b.logs = l.Logs
	}
	return b, nil
}

func readGob(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	data, err := zdec.DecodeAll(raw, nil)
	if err != nil {
		return err
	}
	return gob.NewDecoder(bytes.NewReader(data)).Decode(v)
}

func writeGob(path string, v any) error {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(v); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, zenc.EncodeAll(buf.Bytes(), nil), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Get is the agreed state of a file, if there is one.
func (b *Base) Get(key string) (Rec, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if isLogKey(key) {
		r, ok := b.logs[key]
		return r, ok
	}
	r, ok := b.files[key]
	return r, ok
}

// Set records what both sides now agree on.
func (b *Base) Set(key string, r Rec) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if isLogKey(key) {
		b.logs[key] = r
		b.logsDirty = true
		return
	}
	b.files[key] = r
	b.dirty = true
}

// Delete forgets a file both sides no longer have.
func (b *Base) Delete(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if isLogKey(key) {
		if _, ok := b.logs[key]; ok {
			delete(b.logs, key)
			b.logsDirty = true
		}
		return
	}
	if _, ok := b.files[key]; ok {
		delete(b.files, key)
		b.dirty = true
	}
}

// Keys lists the files under a prefix ("" for all).
func (b *Base) Keys(prefix string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, m := range []map[string]Rec{b.files, b.logs} {
		for k := range m {
			if prefix == "" || k == prefix || strings.HasPrefix(k, prefix+"/") {
				out = append(out, k)
			}
		}
	}
	return out
}

// Len is how many files both sides agree on.
func (b *Base) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.files) + len(b.logs)
}

// Refs is a repository's refs as last agreed.
func (b *Base) Refs(repo string) map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]string{}
	for k, v := range b.refs[repo] {
		out[k] = v
	}
	return out
}

func (b *Base) SetRefs(repo string, refs map[string]string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refs[repo] = refs
	b.dirty = true
}

// Save writes what changed: the logs part whenever asked, the rest when all is true.
func (b *Base) Save(all bool) error {
	if b.path == "" {
		return nil
	}
	b.mu.Lock()
	var logs *logData
	var files *baseData
	if b.logsDirty {
		m := make(map[string]Rec, len(b.logs))
		for k, v := range b.logs {
			m[k] = v
		}
		logs = &logData{Logs: m}
		b.logsDirty = false
	}
	if all && b.dirty {
		m := make(map[string]Rec, len(b.files))
		for k, v := range b.files {
			m[k] = v
		}
		r := make(map[string]map[string]string, len(b.refs))
		for k, v := range b.refs {
			r[k] = v
		}
		files = &baseData{Files: m, Refs: r}
		b.dirty = false
	}
	b.mu.Unlock()
	if logs != nil {
		if err := writeGob(b.path+".logs", logs); err != nil {
			return err
		}
	}
	if files != nil {
		return writeGob(b.path+".base", files)
	}
	return nil
}
