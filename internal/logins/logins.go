// Package logins finds every command-line tool signed in on this computer (GitHub, Google
// Cloud, AWS, Vercel, Modal, Kubernetes, …), each with all of its accounts, and switches,
// adds and signs out accounts the way each tool does it.
//
// Listing reads the tools' own files (and runs a couple of local, offline commands), so it
// takes well under a second. Checking talks to each service to confirm every account still
// works; its answers are kept in ~/.skybuild/state/logins.json and shown with the list.
//
// Tools that hold only one login at a time (Vercel) get more accounts from sky: the other
// logins wait in folders of their own, and switching swaps them in. Nothing here ever reads
// out a token or key: what reaches the app and the agents is who, where, and how to use it.
package logins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"skybuild/internal/model"
	"skybuild/internal/osx"
	"skybuild/internal/paths"
)

// Account is one identity a tool is signed in with.
type Account struct {
	ID      string `json:"id"`               // unique within its tool
	Name    string `json:"name"`             // login, email or profile name
	Detail  string `json:"detail,omitempty"` // project, team, workspace, region…
	Kind    string `json:"kind,omitempty"`   // "service account", "SSO", "access key", "saved"…
	Active  bool   `json:"active"`           // what the tool uses when nothing says otherwise
	State   string `json:"state,omitempty"`  // after a check: "ok", "expired" or "error"; "" = not checked
	Problem string `json:"problem,omitempty"`
	Checked int64  `json:"checked,omitempty"` // unix ms of the last check
	Use     string `json:"use"`               // one command as this account, without switching
	Relogin string `json:"relogin,omitempty"` // command that signs this account in again
	Saved   string `json:"saved,omitempty"`   // folder holding this login while another is active
	Label   string `json:"label,omitempty"`   // your name for it
	Note    string `json:"note,omitempty"`    // what it is for, told to agents

	meta string // a tool's own extra (AWS: the profile's region)
}

// Tool is one command-line tool and the accounts it is signed in with.
type Tool struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	Icon      string    `json:"icon"` // brand name in the desktop app
	CLI       string    `json:"cli"`
	Installed bool      `json:"installed"`
	Accounts  []Account `json:"accounts"`
	Where     string    `json:"where"`             // where its logins live
	CanSwitch bool      `json:"canSwitch"`         // the active account can be changed
	CanRemove bool      `json:"canRemove"`         // accounts can be signed out from here
	Add       string    `json:"add,omitempty"`     // command that adds an account ("" = can't)
	AddName   string    `json:"addName,omitempty"` // what the add command asks a name for ("profile")
	Get       string    `json:"get,omitempty"`     // where to get the tool when it isn't installed
	Switch    string    `json:"switch,omitempty"`  // how to switch for good, in words for agents
	Cloud     bool      `json:"cloud,omitempty"`   // sky creates machines with this login
	Quiet     bool      `json:"quiet,omitempty"`   // not worth a "sign in" offer when signed out
	Multi     bool      `json:"multi"`             // signing in adds an account (or else replaces the one there)
	Error     string    `json:"error,omitempty"`
}

// result is what checking one account found.
type result struct {
	State   string `json:"state"`
	Problem string `json:"problem,omitempty"`
	Name    string `json:"name,omitempty"`   // who it is, for tools whose files don't say
	Detail  string `json:"detail,omitempty"` // replaces the listed detail (AWS account, workspace…)
	At      int64  `json:"at"`
}

// tool is how one CLI is read and driven.
type tool struct {
	id, label, icon, cli string
	where                string
	add, addName, get    string
	switchHint           string
	cloud, quiet, single bool // single: one login at a time, signing in replaces it
	installed            func() bool
	scan                 func(ctx context.Context) ([]Account, error)
	check                func(ctx context.Context, accts []Account) map[string]result
	use                  func(ctx context.Context, a Account) error
	remove               func(ctx context.Context, a Account) error
	// prepare runs before the add command (Vercel puts the current login aside first).
	prepare func(ctx context.Context) error
}

var home = paths.Home()

func tilde(p string) string {
	if rel, err := filepath.Rel(home, p); err == nil && !strings.HasPrefix(rel, "..") {
		return "~/" + filepath.ToSlash(rel)
	}
	return p
}

func byID(id string) (*tool, error) {
	for _, t := range registry() {
		if t.id == id {
			return t, nil
		}
	}
	return nil, fmt.Errorf("no tool %q", id)
}

// List reads every tool's logins, with what the last check found. Notes are keyed by
// NoteKey and fill in your labels.
func List(ctx context.Context, notes map[string]Note) []Tool {
	tools := registry()
	out := make([]Tool, len(tools))
	checks := loadChecks()
	var wg sync.WaitGroup
	for i, t := range tools {
		wg.Add(1)
		go func(i int, t *tool) {
			defer wg.Done()
			out[i] = t.list(ctx, checks, notes)
		}(i, t)
	}
	wg.Wait()
	return out
}

func (t *tool) list(ctx context.Context, checks map[string]result, notes map[string]Note) Tool {
	v := Tool{ID: t.id, Label: t.label, Icon: t.icon, CLI: t.cli, Where: t.where, Add: t.add, AddName: t.addName, Get: t.get,
		Switch: t.switchHint, Cloud: t.cloud, Quiet: t.quiet, Multi: !t.single, CanSwitch: t.use != nil, CanRemove: t.remove != nil, Accounts: []Account{}}
	if t.installed != nil {
		v.Installed = t.installed()
	} else {
		v.Installed = osx.Has(t.cli)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	accts, err := t.scan(ctx)
	if err != nil {
		v.Error = err.Error()
	}
	for _, a := range accts {
		if r, ok := checks[t.id+"\x00"+a.ID]; ok {
			a.State, a.Problem, a.Checked = r.State, r.Problem, r.At
			if r.Name != "" && a.Name == signedIn {
				a.Name = r.Name
			}
			if a.Name == signedIn && r.State != "ok" {
				a.Name = "Signed out"
			}
			if r.Detail != "" {
				a.Detail = r.Detail
			}
		}
		if n, ok := notes[NoteKey(t.id, a.ID)]; ok {
			a.Label, a.Note = n.Label, n.Note
		}
		v.Accounts = append(v.Accounts, a)
	}
	// The active account first, then by name.
	sort.SliceStable(v.Accounts, func(i, j int) bool {
		if v.Accounts[i].Active != v.Accounts[j].Active {
			return v.Accounts[i].Active
		}
		return strings.ToLower(v.Accounts[i].Name) < strings.ToLower(v.Accounts[j].Name)
	})
	if !v.Installed && len(v.Accounts) == 0 {
		v.Add = ""
	}
	return v
}

// signedIn names an account whose tool doesn't say who it is until it is checked.
const signedIn = "Signed in"

// Check asks each service whether every account still works, and keeps the answers. Tools
// run side by side; one that hangs gives up after 25 seconds.
func Check(ctx context.Context, notes map[string]Note) []Tool {
	checks := loadChecks()
	var mu sync.Mutex
	var wg sync.WaitGroup
	now := time.Now().UnixMilli()
	for _, t := range registry() {
		if t.check == nil {
			continue
		}
		wg.Add(1)
		go func(t *tool) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, 25*time.Second)
			defer cancel()
			accts, err := t.scan(c)
			if err != nil || len(accts) == 0 {
				return
			}
			got := t.check(c, accts)
			mu.Lock()
			defer mu.Unlock()
			for id, r := range got {
				r.At = now
				checks[t.id+"\x00"+id] = r
			}
		}(t)
	}
	wg.Wait()
	saveChecks(checks)
	return List(ctx, notes)
}

// Use makes an account the one its tool uses from now on.
func Use(ctx context.Context, toolID, accountID string) error {
	t, a, err := find(ctx, toolID, accountID)
	if err != nil {
		return err
	}
	if t.use == nil {
		return fmt.Errorf("%s has no active account to switch; pick one per command instead", t.label)
	}
	if a.Active {
		return nil
	}
	return t.use(ctx, a)
}

// Remove signs an account out of its tool.
func Remove(ctx context.Context, toolID, accountID string) error {
	t, a, err := find(ctx, toolID, accountID)
	if err != nil {
		return err
	}
	if t.remove == nil {
		return fmt.Errorf("%s accounts can't be signed out from here", t.label)
	}
	if err := t.remove(ctx, a); err != nil {
		return err
	}
	checks := loadChecks()
	delete(checks, t.id+"\x00"+a.ID)
	saveChecks(checks)
	return nil
}

// Command is the command to run in a terminal to add an account to a tool (accountID ""),
// or to sign one in again. name fills a tool's {name} (a new AWS or Modal profile).
func Command(ctx context.Context, toolID, accountID, name string) (string, error) {
	t, err := byID(toolID)
	if err != nil {
		return "", err
	}
	if accountID != "" {
		_, a, err := find(ctx, toolID, accountID)
		if err != nil {
			return "", err
		}
		if a.Relogin == "" {
			return "", fmt.Errorf("%s can't sign %s in again from here", t.label, a.Name)
		}
		return a.Relogin, nil
	}
	if t.add == "" {
		return "", fmt.Errorf("%s accounts are added outside %s", t.label, t.cli)
	}
	cmd := t.add
	if t.addName != "" {
		name = strings.TrimSpace(name)
		if !validName(name) {
			return "", fmt.Errorf("a %s name is letters, digits, dots, dashes and underscores", t.addName)
		}
		cmd = strings.ReplaceAll(cmd, "{name}", name)
	}
	if t.prepare != nil {
		if err := t.prepare(ctx); err != nil {
			return "", err
		}
	}
	return cmd, nil
}

func validName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func find(ctx context.Context, toolID, accountID string) (*tool, Account, error) {
	t, err := byID(toolID)
	if err != nil {
		return nil, Account{}, err
	}
	accts, err := t.scan(ctx)
	if err != nil {
		return nil, Account{}, err
	}
	for _, a := range accts {
		if a.ID == accountID {
			return t, a, nil
		}
	}
	return nil, Account{}, fmt.Errorf("%s isn't signed in to %s any more", t.label, accountID)
}

// ---------- your labels and notes ----------

// Note is what you call an account and what it is for.
type Note = model.LoginNote

// NoteKey is where an account's note is kept.
func NoteKey(toolID, accountID string) string { return toolID + ":" + accountID }

// ---------- what checks found ----------

func checksPath() string { return filepath.Join(paths.State(), "logins.json") }

var checksMu sync.Mutex

func loadChecks() map[string]result {
	checksMu.Lock()
	defer checksMu.Unlock()
	out := map[string]result{}
	b, err := os.ReadFile(checksPath())
	if err != nil {
		return out
	}
	var v struct {
		Checks map[string]result `json:"checks"`
	}
	if json.Unmarshal(b, &v) == nil && v.Checks != nil {
		for k, r := range v.Checks {
			out[strings.Replace(k, "/", "\x00", 1)] = r
		}
	}
	return out
}

func saveChecks(m map[string]result) {
	checksMu.Lock()
	defer checksMu.Unlock()
	disk := map[string]result{}
	for k, r := range m {
		disk[strings.Replace(k, "\x00", "/", 1)] = r
	}
	b, _ := json.MarshalIndent(map[string]any{"checks": disk}, "", "  ")
	_ = writeFile(checksPath(), b, 0o600)
}

// LastCheck is when accounts were last checked (zero if never).
func LastCheck() time.Time {
	var last int64
	for _, r := range loadChecks() {
		last = max(last, r.At)
	}
	if last == 0 {
		return time.Time{}
	}
	return time.UnixMilli(last)
}

// ---------- helpers ----------

// writeFile replaces a file in one step, so a tool never reads half of it.
func writeFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// A temp file of its own: every Lungo window may write the same file at once.
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".sky-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, mode)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// run runs a tool's command and returns its output; the error carries the tool's own words.
func run(ctx context.Context, name string, args ...string) (string, error) {
	r, err := osx.Exec(ctx, osx.Cmd{Name: name, Args: args, Stdin: strings.NewReader("")})
	if err != nil {
		msg := firstLine(r.Stderr)
		if msg == "" {
			msg = firstLine(r.Stdout)
		}
		if msg == "" {
			msg = err.Error()
		}
		return r.Stdout, errors.New(msg)
	}
	return r.Stdout, nil
}

// firstLine is the first line that says something, without a tool's "ERROR:" prefix.
func firstLine(s string) string {
	for _, l := range strings.Split(stripANSI(s), "\n") {
		l = strings.TrimSpace(l)
		for _, p := range []string{"ERROR:", "Error:", "error:", "aws: [ERROR]:", "X ", "✖ "} {
			l = strings.TrimSpace(strings.TrimPrefix(l, p))
		}
		if l != "" {
			if len(l) > 160 {
				l = l[:157] + "…"
			}
			return l
		}
	}
	return ""
}

func fileHash(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// shq quotes a word for a shell command shown to people and agents, only when it needs it.
func shq(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./@:=+,", r)) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

// shqPath quotes a path, keeping a leading ~/ outside the quotes so the shell expands it.
func shqPath(p string) string {
	p = tilde(p)
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if shq(rest) == rest {
			return p
		}
		return `"$HOME/` + strings.NewReplacer(`"`, `\"`, `$`, `\$`, "`", "\\`", `\`, `\\`).Replace(rest) + `"`
	}
	return shq(p)
}
