//go:build linux

package wsync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// inotify: one watch per folder (not under a skipped one), added as folders appear. What it
// says is kept in a queue (watchq.go) until the sync reads it, so reading events never waits:
// a folder that appears while the sync is busy is watched at once, and the kernel's queue
// doesn't overflow behind a busy reader.

const inMask = unix.IN_MODIFY | unix.IN_ATTRIB | unix.IN_CLOSE_WRITE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
	unix.IN_CREATE | unix.IN_DELETE | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_DONT_FOLLOW | unix.IN_ONLYDIR

type inWatch struct {
	fd    int
	mu    sync.Mutex
	dirs  map[int32]string // watch → folder
	roots []string
	short bool // a folder couldn't be watched (too many watches): said once
}

// rel is the path of a folder relative to the watched root it is under.
func (w *inWatch) rel(dir string) (string, bool) {
	for _, r := range w.roots {
		if rel, ok := relUnder(r, dir); ok {
			return rel, true
		}
	}
	return "", false
}

// addTree watches a folder and the folders under it. It says whether one couldn't be watched
// for want of watches (fs.inotify.max_user_watches), the first time: what changes there is
// only seen when everything is looked over.
func (w *inWatch) addTree(dir string) (short bool) {
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if rel, ok := w.rel(p); ok && SkippedDir(rel) {
			return filepath.SkipDir
		}
		wd, err := unix.InotifyAddWatch(w.fd, p, inMask)
		if err != nil {
			if (err == unix.ENOSPC || err == unix.ENOMEM) && !w.short {
				w.short, short = true, true
			}
			return nil
		}
		w.mu.Lock()
		w.dirs[int32(wd)] = p
		w.mu.Unlock()
		return nil
	})
	return short
}

func (Local) Watch(ctx context.Context, roots []string) (<-chan []string, error) {
	if len(roots) == 0 {
		return nil, errors.New("nothing to watch")
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	w := &inWatch{fd: fd, dirs: map[int32]string{}, roots: roots}
	q := newWatchQueue(ctx, 150*time.Millisecond) // what changes together goes together
	for _, r := range roots {
		os.MkdirAll(r, 0o755)
		if w.addTree(r) {
			q.add(nil, true)
		}
	}
	go func() {
		<-ctx.Done()
		unix.Close(fd)
	}()
	go func() { // read events
		defer q.close()
		buf := make([]byte, 1<<16)
		for {
			n, err := unix.Read(fd, buf)
			if err != nil || n <= 0 {
				if err == unix.EINTR {
					continue
				}
				return
			}
			var batch []string
			rescan := false
			for off := 0; off+unix.SizeofInotifyEvent <= n; {
				ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
				name := ""
				if ev.Len > 0 {
					b := buf[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(ev.Len)]
					for i, c := range b {
						if c == 0 {
							b = b[:i]
							break
						}
					}
					name = string(b)
				}
				off += unix.SizeofInotifyEvent + int(ev.Len)
				if ev.Mask&unix.IN_Q_OVERFLOW != 0 {
					rescan = true // the kernel dropped news
					continue
				}
				w.mu.Lock()
				dir := w.dirs[ev.Wd]
				if ev.Mask&unix.IN_IGNORED != 0 {
					delete(w.dirs, ev.Wd)
				}
				w.mu.Unlock()
				if dir == "" {
					continue
				}
				p := dir
				if name != "" {
					p = filepath.Join(dir, name)
				}
				if ev.Mask&unix.IN_ISDIR != 0 && ev.Mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 {
					// Its files may be there already: the folder's path asks for a look at all of it.
					if w.addTree(p) {
						rescan = true
					}
				}
				batch = append(batch, p)
			}
			q.add(batch, rescan)
		}
	}()
	return q.out, nil
}
