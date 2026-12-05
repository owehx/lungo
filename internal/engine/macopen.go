package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"skybuild/internal/paths"
	"skybuild/internal/wsync"
)

// Showing on this Mac what an agent on a machine made.
//
// An agent on a machine makes something (a report, a screenshot, a folder of results, a dev
// server) and the person, at their Mac, says "open it" or "show me in Finder". The machine has
// no screen. So while this Mac is linked to it (ShareClipboard's connection), the machine has a
// stand-in `open` (and xdg-open) that asks the Mac, and the Mac does what `open` does here:
//
//   - A file or folder in a synced folder is on the Mac already, at the same place: it waits a
//     moment for the sync to bring the latest, then opens the Mac's copy.
//   - Anything else is brought over to ~/Downloads/<machine>/ first (again there: updated).
//   - http://localhost:3000 is the machine's: the port is forwarded here, and the page opens
//     in the Mac's browser; a sign-in's localhost redirect is forwarded too, so a CLI's browser
//     login there completes. Other web pages simply open.
//
// The machine may show things, not run them. A file opens in its app only if it's a document,
// a picture, a video and the like; a script, an app or an installer is shown in Finder instead.
// Files brought over are marked as downloaded (quarantine), as a browser does, so macOS checks
// them if they're opened by hand. Only web pages (http, https) open as URLs.
//
// Agents learn of it from a skill written on the machine (show-on-mac): told "open it", they run
// `open` and tell the person where it is.

const (
	openDir      = ".cache/sky/open"
	openShimMark = "open stand-in from sky"
	openSkill    = "show-on-mac"
	openMaxBytes = 2 << 30 // what one request may bring over
	openMaxFiles = 20000
	openPerMin   = 30
)

// openSyncWait is how long the sync gets to bring a file in a synced folder.
var openSyncWait = 20 * time.Second

// openShim is the stand-in open (and xdg-open) on a machine: it writes a request for the Mac
// and waits for the answer.
const openShim = `#!/bin/sh
# ` + openShimMark + `: opens things on your Mac, from this machine.
#   open <file>      opens it on the Mac (a document in its app; a script or app is shown in Finder)
#   open -R <path>   shows it in Finder on the Mac
#   open <folder>    opens the folder in Finder on the Mac
#   open <url>       opens the page in the Mac's browser (localhost ports are forwarded)
# Files outside a synced folder are brought over to ~/Downloads/<machine>/ on the Mac first.
d="${SKY_OPEN_DIR:-$HOME/.cache/sky/open}"
nl='
'
reveal=0 n=0 skip=0 ended=0 req=""
for a in "$@"; do
  if [ "$skip" = 1 ]; then skip=0; continue; fi
  if [ "$ended" = 0 ]; then
    case "$a" in
      --) ended=1; continue ;;
      --args) break ;;
      -R|--reveal) reveal=1; continue ;;
      -a|-b|-u|-s|--env|--stdin|--stdout|--stderr) skip=1; continue ;;
      --help) sed -n '2,7p' "$0" | cut -c3-; exit 0 ;;
      -?*) continue ;;
    esac
  fi
  case "$a" in *"$nl"*) echo "open: a name with a line break in it can't be opened" >&2; exit 1 ;; esac
  case "$a" in file://*) a=${a#file://} ;; esac
  if [ -e "$a" ] || [ -L "$a" ]; then
    p=$(readlink -f -- "$a") || { echo "open: $a: can't tell where it is" >&2; exit 1; }
    req="${req}path $p$nl"
  else
    case "$a" in
      http://*|https://*) req="${req}url $a$nl" ;;
      localhost|localhost:*|localhost/*|127.0.0.1:*|0.0.0.0:*) req="${req}url http://$a$nl" ;;
      *) echo "open: $a: no such file or folder" >&2; exit 1 ;;
    esac
  fi
  n=$((n+1))
done
if [ "$n" = 0 ]; then echo "usage: open [-R] <file, folder or web address>..." >&2; exit 1; fi
linked() { [ -n "$(find "$d/alive" -mmin -2 2>/dev/null)" ]; }
if ! linked; then
  echo "open: the Mac isn't linked to this machine right now (Lungo, or sky ws run, isn't running there), so nothing opened." >&2
  exit 1
fi
id="$(date +%s)-$$"
mkdir -p "$d/req" "$d/done" || exit 1
printf 'reveal %s\n%s' "$reveal" "$req" > "$d/req/.$id" && mv "$d/req/.$id" "$d/req/$id" || exit 1
i=0
while [ ! -e "$d/done/$id" ]; do
  sleep 0.2
  i=$((i+1))
  if [ $((i % 50)) = 0 ] && ! linked; then
    rm -f "$d/req/$id"; echo "open: the Mac went away before it answered" >&2; exit 1
  fi
  if [ "$i" -ge 3000 ]; then
    rm -f "$d/req/$id"; echo "open: the Mac didn't answer in 10 minutes" >&2; exit 1
  fi
done
st=$(head -n 1 "$d/done/$id")
tail -n +2 "$d/done/$id"
rm -f "$d/done/$id"
[ "$st" = ok ]
`

// What a file may be opened in its app as: documents, pictures, sound and video. Anything
// else (scripts, apps, installers, links, archives) is shown in Finder, not opened: opening a
// .command, a .py (Python Launcher) or a .terminal file runs it.
var openSafeExt = map[string]bool{}

func init() {
	for _, x := range strings.Fields(`pdf png jpg jpeg gif webp heic heif avif svg tif tiff bmp ico
		mp4 mov m4v webm mkv avi mp3 wav m4a aac flac ogg aiff
		txt md markdown csv tsv log json jsonl yaml yml toml xml rtf html htm
		doc docx xls xlsx ppt pptx key numbers pages odt ods odp epub`) {
		openSafeExt["."+x] = true
	}
}

// openRequest is what the stand-in asked.
type openRequest struct {
	id     string
	reveal bool
	paths  []string // absolute, on the machine
	urls   []string
}

func parseOpenRequest(id string, b []byte) openRequest {
	q := openRequest{id: id}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(line, " ")
		switch k {
		case "reveal":
			q.reveal = v == "1"
		case "path":
			if strings.HasPrefix(v, "/") {
				q.paths = append(q.paths, path.Clean(v))
			}
		case "url":
			q.urls = append(q.urls, v)
		}
	}
	return q
}

// macLink answers one machine's open requests while ctx lasts.
type macLink struct {
	e       *Engine
	r       wsync.Endpoint
	machine string
	home    string
	dir     string // the machine's open folder
	o       ClipOptions
	recent  []time.Time
}

func (o *ClipOptions) openDefaults() {
	if o.OpenDir == "" {
		o.OpenDir = openDir
	}
	if o.Downloads == "" {
		o.Downloads = filepath.Join(paths.Home(), "Downloads")
	}
	if o.Opener == nil {
		o.Opener = func(args ...string) error {
			out, err := exec.Command("/usr/bin/open", args...).CombinedOutput()
			if err != nil && len(bytes.TrimSpace(out)) > 0 {
				return errors.New(strings.TrimSpace(string(out)))
			}
			return err
		}
	}
	if o.Folders == nil {
		o.Folders = func() []SyncedFolder {
			l, _ := SyncedFolders()
			return l
		}
	}
	if o.Log == nil {
		o.Log = func(string, string) {}
	}
}

// ShowOnMac answers a machine's `open` (see the top of this file) while ctx lasts, over a
// connection to its agent.
func (e *Engine) ShowOnMac(ctx context.Context, r wsync.Endpoint, home, machine string, o ClipOptions) error {
	o.openDefaults()
	l := &macLink{e: e, r: r, machine: machine, home: home, dir: home + "/" + o.OpenDir, o: o}
	if err := l.install(ctx); err != nil {
		return err
	}
	if err := l.alive(ctx); err != nil {
		return err
	}
	defer func() { // the Mac stops answering: the stand-in says so at once
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.Remove(c, l.dir, l.dir+"/alive")
	}()
	l.tidy(ctx)
	events, err := r.Watch(ctx, []string{l.dir + "/req"})
	if err != nil {
		o.Log("warn", "watching for open requests on "+machine+": "+err.Error()+" (looking every few seconds instead)")
	}
	poll := time.NewTicker(3 * time.Second)
	defer poll.Stop()
	beat := time.NewTicker(30 * time.Second)
	defer beat.Stop()
	for {
		if err := l.answerAll(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-events:
			if !ok {
				events = nil
			}
		case <-poll.C:
		case <-beat.C:
			if err := l.alive(ctx); err != nil {
				return err
			}
		}
	}
}

func (l *macLink) alive(ctx context.Context) error {
	return l.r.Put(ctx, l.dir+"/alive", 0, nil, &wsync.Meta{Mode: 0o600, Mtime: time.Now().UnixNano()})
}

// install puts the stand-ins in the machine's ~/.local/bin (never over a real open or xdg-open
// there) and the skill that tells agents about them.
func (l *macLink) install(ctx context.Context) error {
	for _, name := range []string{"open", "xdg-open"} {
		if err := l.putMarked(ctx, l.home+"/.local/bin/"+name, openShim, openShimMark, 0o755); err != nil {
			return err
		}
	}
	return l.putMarked(ctx, l.home+"/.claude/skills/"+openSkill+"/SKILL.md", l.skill(), "written by sky ("+openSkill+")", 0o644)
}

// putMarked writes a file of ours, unless something else is there.
func (l *macLink) putMarked(ctx context.Context, p, content, mark string, mode uint32) error {
	st, err := l.r.Stat(ctx, "/", []string{strings.TrimPrefix(p, "/")})
	if err != nil {
		return err
	}
	if len(st) == 1 && st[0].Exists() {
		b, err := l.r.Read(ctx, p, 0, 256<<10)
		if err != nil {
			return err
		}
		if string(b) == content {
			return nil
		}
		if !bytes.Contains(b, []byte(mark)) {
			l.o.Log("warn", fmt.Sprintf("%s on %s isn't sky's: left as it is", p, l.machine))
			return nil
		}
	}
	return l.r.Put(ctx, p, 0, []byte(content), &wsync.Meta{Mode: mode, Mtime: time.Now().UnixNano()})
}

func (l *macLink) folders() []SyncedFolder {
	var out []SyncedFolder
	for _, f := range l.o.Folders() {
		if f.Machine == l.machine {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Remote < out[j].Remote })
	return out
}

func (l *macLink) skill() string {
	var synced strings.Builder
	for _, f := range l.folders() {
		fmt.Fprintf(&synced, "- `%s` here is `%s` on the Mac\n", f.Remote, f.Local)
	}
	if synced.Len() == 0 {
		synced.WriteString("- (none yet)\n")
	}
	dl := filepath.Join(l.o.Downloads, l.machine)
	return `---
name: ` + openSkill + `
description: The person works at their Mac, not on this machine. Use this whenever they want to see, open, look at, download or get something that is here — a file, picture, PDF, report, folder, web page or dev server ("open it", "show me", "open it in Finder", "open the folder", "put it on my Mac", "pull it local", "open localhost:3000").
---

<!-- written by sky (` + openSkill + `) while the Mac is linked; changes here are replaced -->

# Showing things on the person's Mac

You are on ` + l.machine + `, a machine in the cloud. The person sits at their Mac and sees this
session in Lungo. ` + "`open`" + ` here opens things there, on their screen:

| Here | On their Mac |
| --- | --- |
| ` + "`open <file>`" + ` | opens it in its app (Preview, Numbers, the browser…); a script, app or installer is only shown in Finder |
| ` + "`open -R <file or folder>`" + ` | shows it, selected, in Finder |
| ` + "`open <folder>`" + ` | opens the folder in Finder |
| ` + "`open http://localhost:<port>/…`" + ` | forwards the port and opens the page in their browser |
| ` + "`open https://…`" + ` | opens the page in their browser |

Synced folders are on the Mac already, kept the same both ways:
` + synced.String() + `
Anything else is brought over to ` + "`" + dl + "`" + ` first (a folder without node_modules,
.venv and the like; up to 2 GB). ` + "`open`" + ` prints where it is on the Mac: tell the person.

When they ask to "open it in Finder", use ` + "`open -R`" + `. Don't hand them scp commands or
paths on this machine to copy by hand. If ` + "`open`" + ` says the Mac isn't linked, say so: Lungo
(or ` + "`sky ws run`" + `) isn't running on the Mac.
`
}

// tidy clears what's left from before: requests nobody waits for any more, unread answers.
func (l *macLink) tidy(ctx context.Context) {
	for _, sub := range []string{"req", "done"} {
		ents, err := l.r.Scan(ctx, l.dir+"/"+sub)
		if err != nil {
			continue
		}
		for _, en := range ents {
			age := time.Since(time.Unix(0, en.Mtime))
			if (sub == "req" && age > 10*time.Minute) || (sub == "done" && age > time.Hour) {
				l.r.Remove(ctx, l.dir+"/"+sub, l.dir+"/"+sub+"/"+en.Path)
			}
		}
	}
}

// answerAll answers the requests waiting, oldest first.
func (l *macLink) answerAll(ctx context.Context) error {
	ents, err := l.r.Scan(ctx, l.dir+"/req")
	if err != nil {
		return err
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Mtime < ents[j].Mtime })
	for _, en := range ents {
		if en.Kind != wsync.KFile || strings.Contains(en.Path, "/") || strings.HasPrefix(en.Path, ".") {
			continue
		}
		p := l.dir + "/req/" + en.Path
		b, err := l.r.Read(ctx, p, 0, 64<<10)
		if err != nil {
			return err
		}
		if err := l.r.Remove(ctx, l.dir+"/req", p); err != nil {
			return err
		}
		ok, msg := l.answer(ctx, parseOpenRequest(en.Path, b))
		st := "ok"
		if !ok {
			st = "fail"
		}
		l.o.Log("info", fmt.Sprintf("open from %s: %s", l.machine, strings.ReplaceAll(strings.TrimSpace(msg), "\n", "; ")))
		if err := l.r.Put(ctx, l.dir+"/done/"+en.Path, 0, []byte(st+"\n"+msg), &wsync.Meta{Mode: 0o600, Mtime: time.Now().UnixNano()}); err != nil {
			return err
		}
	}
	return nil
}

func (l *macLink) answer(ctx context.Context, q openRequest) (bool, string) {
	now := time.Now()
	kept := l.recent[:0]
	for _, t := range l.recent {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	l.recent = kept
	if len(l.recent) >= openPerMin {
		return false, fmt.Sprintf("open: not opened: more than %d opens in a minute\n", openPerMin)
	}
	l.recent = append(l.recent, now)
	var out strings.Builder
	ok := true
	for _, p := range q.paths {
		msg, err := l.openPath(ctx, p, q.reveal)
		if err != nil {
			ok = false
			fmt.Fprintf(&out, "open: %s: %v\n", p, err)
			continue
		}
		out.WriteString(msg + "\n")
	}
	for _, u := range q.urls {
		msg, err := l.openURL(ctx, u)
		if err != nil {
			ok = false
			fmt.Fprintf(&out, "open: %s: %v\n", u, err)
			continue
		}
		out.WriteString(msg + "\n")
	}
	return ok, out.String()
}

// ---------- files and folders ----------

func (l *macLink) openPath(ctx context.Context, p string, reveal bool) (string, error) {
	st, err := l.r.Stat(ctx, "/", []string{strings.TrimPrefix(p, "/")})
	if err != nil {
		return "", err
	}
	if len(st) != 1 || !st[0].Exists() {
		return "", errors.New("not there")
	}
	src := st[0]
	if src.Kind == wsync.KLink { // the stand-in resolved links; one now is a race
		return "", errors.New("it's a link")
	}
	local, note, err := l.onMac(ctx, p, src)
	if err != nil {
		return "", err
	}
	name := filepath.Base(local)
	var args []string
	var did string
	switch {
	case reveal:
		args, did = []string{"-R", local}, "Shown in Finder on the Mac"
	case src.Kind == wsync.KDir:
		args, did = []string{local}, "Opened the folder in Finder on the Mac"
	case openSafeExt[strings.ToLower(filepath.Ext(local))]:
		args, did = []string{local}, "Opened "+name+" on the Mac"
	default:
		args, did = []string{"-R", local}, "Shown in Finder on the Mac (not opened: opening a file like "+name+" could run it)"
	}
	if err := l.o.Opener(args...); err != nil {
		return "", fmt.Errorf("the Mac couldn't open it: %v", err)
	}
	msg := did + ": " + local
	if note != "" {
		msg += "\n  (" + note + ")"
	}
	return msg, nil
}

// onMac is where a machine's file or folder is on the Mac: in a synced folder, the Mac's copy
// once the sync has brought it; otherwise brought over to Downloads.
func (l *macLink) onMac(ctx context.Context, p string, src wsync.Entry) (string, string, error) {
	note := ""
	for _, f := range l.folders() {
		rel, ok := relUnder(f.Remote, p)
		if !ok {
			continue
		}
		if rel != "" && syncSkips(rel) {
			note = "it's in a folder the sync leaves out, so it was brought over to Downloads"
			break
		}
		local := filepath.Join(f.Local, filepath.FromSlash(rel))
		if l.waitSynced(ctx, local, src) {
			real, err := filepath.EvalSymlinks(local)
			root, _ := filepath.EvalSymlinks(f.Local)
			if err != nil || (real != root && !strings.HasPrefix(real, root+string(filepath.Separator))) {
				return "", "", errors.New("on the Mac it's a link to somewhere outside the synced folder")
			}
			return local, "", nil
		}
		note = "the sync hadn't brought it over yet, so it was brought over to Downloads"
		break
	}
	local, err := l.bring(ctx, p, src)
	if err != nil {
		return "", "", err
	}
	return local, note, nil
}

// relUnder is p's path inside root, if it's in it ("" for root itself).
func relUnder(root, p string) (string, bool) {
	root = strings.TrimSuffix(root, "/")
	if p == root {
		return "", true
	}
	if rest, ok := strings.CutPrefix(p, root+"/"); ok {
		return rest, true
	}
	return "", false
}

// syncSkips says whether the sync leaves a path out (it, or a folder it's in).
func syncSkips(rel string) bool {
	parts := strings.Split(rel, "/")
	for i := range parts {
		if wsync.SkippedDir(strings.Join(parts[:i+1], "/")) {
			return true
		}
	}
	return wsync.Skipped(rel)
}

// waitSynced waits a little for the Mac's copy of a synced file to be the machine's.
func (l *macLink) waitSynced(ctx context.Context, local string, src wsync.Entry) bool {
	end := time.Now().Add(openSyncWait)
	for {
		if fi, err := os.Stat(local); err == nil {
			if src.Kind == wsync.KDir && fi.IsDir() {
				return true
			}
			if src.Kind == wsync.KFile && fi.Mode().IsRegular() && fi.Size() == src.Size &&
				fi.ModTime().UnixNano() >= src.Mtime-2*int64(time.Second) {
				return true
			}
		}
		if time.Now().After(end) || ctx.Err() != nil {
			return false
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// bring copies a file or folder from the machine to ~/Downloads/<machine>/, or updates the
// copy brought before.
func (l *macLink) bring(ctx context.Context, p string, src wsync.Entry) (string, error) {
	files := []wsync.Entry{{Path: "", Kind: wsync.KFile, Size: src.Size, Mtime: src.Mtime, Mode: src.Mode}}
	if src.Kind == wsync.KDir {
		ents, err := l.r.Scan(ctx, p)
		if err != nil {
			return "", err
		}
		files = files[:0]
		for _, en := range ents {
			if en.Kind == wsync.KFile {
				files = append(files, en)
			}
		}
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	if total > openMaxBytes || len(files) > openMaxFiles {
		return "", fmt.Errorf("too big to bring over (%s in %d files); it stays on %s", byteSize(total), len(files), l.machine)
	}
	base := filepath.Join(l.o.Downloads, l.machine)
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	source := l.machine + ":" + p
	dest := pickDest(base, path.Base(p), src.Kind == wsync.KDir, source)
	if src.Kind == wsync.KDir {
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return "", err
		}
	}
	var small []wsync.Entry
	flush := func() error {
		if len(small) == 0 {
			return nil
		}
		ps := make([]string, len(small))
		for i, f := range small {
			ps[i] = p + "/" + f.Path
		}
		got, err := l.r.ReadMany(ctx, ps)
		if err != nil {
			return err
		}
		for i, fd := range got {
			if fd.Meta.Mtime < 0 {
				continue // gone meanwhile
			}
			if err := writeBrought(filepath.Join(dest, filepath.FromSlash(small[i].Path)), fd.Data, fd.Meta.Mode, fd.Meta.Mtime); err != nil {
				return err
			}
		}
		small = small[:0]
		return nil
	}
	var batch int64
	for _, f := range files {
		target := dest
		from := p
		if f.Path != "" {
			target = filepath.Join(dest, filepath.FromSlash(f.Path))
			from = p + "/" + f.Path
		}
		if fi, err := os.Stat(target); err == nil && fi.Size() == f.Size && fi.ModTime().UnixNano()/1e9 == f.Mtime/1e9 {
			continue // brought before, unchanged
		}
		if f.Path != "" && f.Size <= 1<<20 {
			small = append(small, f)
			batch += f.Size
			if len(small) >= 256 || batch >= 8<<20 {
				if err := flush(); err != nil {
					return "", err
				}
				batch = 0
			}
			continue
		}
		if err := l.bringBig(ctx, from, target, f); err != nil {
			return "", err
		}
	}
	if err := flush(); err != nil {
		return "", err
	}
	setSource(dest, source) // so the next time updates this copy
	return dest, nil
}

// bringBig copies one file in pieces.
func (l *macLink) bringBig(ctx context.Context, from, target string, f wsync.Entry) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	tmp := target + ".sky-part"
	w, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	const piece = 4 << 20
	for off := int64(0); off < f.Size; {
		b, err := l.r.Read(ctx, from, off, min(piece, f.Size-off))
		if err != nil {
			w.Close()
			return err
		}
		if len(b) == 0 {
			break // shorter now
		}
		if _, err := w.Write(b); err != nil {
			w.Close()
			return err
		}
		off += int64(len(b))
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := finishBrought(tmp, f.Mode, f.Mtime); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func writeBrought(target string, data []byte, mode uint32, mtime int64) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	tmp := target + ".sky-part"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := finishBrought(tmp, mode, mtime); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, target)
}

// finishBrought gives a brought file its mode (the owner's bits; never setuid and the like)
// and time, and marks it as downloaded.
func finishBrought(p string, mode uint32, mtime int64) error {
	m := fs.FileMode(mode&0o755 | 0o600)
	if err := os.Chmod(p, m); err != nil {
		return err
	}
	t := time.Unix(0, mtime)
	if err := os.Chtimes(p, t, t); err != nil {
		return err
	}
	quarantine(p)
	return nil
}

// pickDest is where something brought over goes: the copy brought before of the same thing,
// or a free name ("report 2.pdf").
func pickDest(base, name string, dir bool, source string) string {
	if name == "" || name == "/" || name == "." {
		name = "files"
	}
	ext := ""
	if !dir {
		ext = filepath.Ext(name)
	}
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		cand := filepath.Join(base, name)
		if i > 1 {
			cand = filepath.Join(base, stem+" "+strconv.Itoa(i)+ext)
		}
		fi, err := os.Lstat(cand)
		if errors.Is(err, fs.ErrNotExist) {
			return cand
		}
		if err == nil && fi.IsDir() == dir && fi.Mode()&fs.ModeSymlink == 0 && sourceOf(cand) == source {
			return cand
		}
	}
}

// ---------- web pages ----------

func isLocalHost(h string) bool {
	switch h {
	case "localhost", "127.0.0.1", "0.0.0.0", "::1", "[::1]":
		return true
	}
	return false
}

func (l *macLink) openURL(ctx context.Context, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("only web pages (http, https) open on the Mac")
	}
	var notes []string
	if isLocalHost(u.Hostname()) {
		port := u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
		}
		n, _ := strconv.Atoi(port)
		local, err := l.o.forward(ctx, l.e, l.machine, n, 0)
		if err != nil {
			return "", err
		}
		u.Host = "localhost:" + strconv.Itoa(local)
		if local != n {
			notes = append(notes, fmt.Sprintf("port %d here is localhost:%d on the Mac (%d is taken there)", n, local, n))
		}
	}
	// A sign-in comes back to a port on this machine: forward it, the same number, so the
	// browser on the Mac can finish it.
	q := u.Query()
	for k, vs := range q {
		lk := strings.ToLower(k)
		if !strings.Contains(lk, "redirect") && !strings.Contains(lk, "callback") {
			continue
		}
		for _, v := range vs {
			ru, err := url.Parse(v)
			if err != nil || !isLocalHost(ru.Hostname()) || ru.Port() == "" {
				continue
			}
			n, _ := strconv.Atoi(ru.Port())
			got, err := l.o.forward(ctx, l.e, l.machine, n, n)
			if err != nil || got != n {
				notes = append(notes, fmt.Sprintf("the sign-in returns to port %d, which couldn't be forwarded to the Mac", n))
				continue
			}
			notes = append(notes, fmt.Sprintf("the sign-in's return to port %d is forwarded", n))
		}
	}
	if err := l.o.Opener(u.String()); err != nil {
		return "", fmt.Errorf("the Mac couldn't open it: %v", err)
	}
	msg := "Opened " + u.String() + " in the Mac's browser"
	if len(notes) > 0 {
		msg += "\n  (" + strings.Join(notes, "; ") + ")"
	}
	return msg, nil
}

// forward makes a machine's port reachable on this Mac; it says the port here.
func (o ClipOptions) forward(ctx context.Context, e *Engine, machine string, remote, local int) (int, error) {
	if o.Forward != nil {
		return o.Forward(remote, local)
	}
	if t := e.tunnelFor(machine, remote); t != nil {
		return t.LocalPort, nil
	}
	if local != 0 && freePort(local) != local {
		return 0, fmt.Errorf("port %d is taken on the Mac", local)
	}
	t, err := e.Forward(ctx, machine, remote, local)
	if err != nil {
		return 0, err
	}
	return t.LocalPort, nil
}

func (e *Engine) tunnelFor(machine string, remote int) *Tunnel {
	e.tunnels.mu.Lock()
	defer e.tunnels.mu.Unlock()
	return e.tunnels.list[fmt.Sprintf("%s:%d", machine, remote)]
}
