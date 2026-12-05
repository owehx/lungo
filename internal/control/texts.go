package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofrs/flock"

	"skybuild/internal/engine"
	"skybuild/internal/paths"
)

// Texts: when a session on any device needs the person and they're away from the Mac, a text
// goes to their phone (iMessage, to their own address), and what they text back goes into that
// session. Off until they turn it on (sky texts on --to <their own address>). One process on
// the Mac runs it, whichever of Lungo and `sky ws run` takes the lock first.
//
// Every text the bridge sends starts with TextMark: in a note-to-self thread Messages shows
// each of them again as if it came in (several times over, through iCloud), and the mark keeps
// them from being read back as replies.

// TextMark starts every text the bridge sends.
const TextMark = "🤖"

// TextsConfig is the setting (~/.skybuild/texts.json).
type TextsConfig struct {
	On        bool   `json:"on"`
	To        string `json:"to,omitempty"`            // the person's own iMessage address
	WaitSecs  int    `json:"wait_seconds,omitempty"`  // a session waits this long before a text (default 120)
	IdleSecs  int    `json:"idle_seconds,omitempty"`  // away: the Mac untouched this long (default 120), or locked
	PerHour   int    `json:"per_hour,omitempty"`      // at most this many texts about sessions an hour (default 6)
	ReplyMins int    `json:"reply_minutes,omitempty"` // a reply counts for a text this long after it (default 60)
}

func (c TextsConfig) Wait() time.Duration { return secsOr(c.WaitSecs, 120) }
func (c TextsConfig) Idle() time.Duration { return secsOr(c.IdleSecs, 120) }
func (c TextsConfig) Window() time.Duration {
	if c.ReplyMins <= 0 {
		return time.Hour
	}
	return time.Duration(c.ReplyMins) * time.Minute
}
func (c TextsConfig) Cap() int {
	if c.PerHour <= 0 {
		return 6
	}
	return c.PerHour
}

// hardCap bounds every text in an hour, replies to the person's texts included: nothing the
// bridge does can turn into a stream of texts.
func (c TextsConfig) hardCap() int { return max(20, 3*c.Cap()) }

func secsOr(n, def int) time.Duration {
	if n <= 0 {
		n = def
	}
	return time.Duration(n) * time.Second
}

func TextsFile() string       { return filepath.Join(paths.Root(), "texts.json") }
func textsStateFile() string  { return filepath.Join(paths.State(), "texts.json") }
func textsLockFile() string   { return filepath.Join(paths.State(), "texts.lock") }
func textsRunnerFile() string { return filepath.Join(paths.State(), "texts-runner.json") }
func textsLogFile() string    { return filepath.Join(paths.Logs(), "texts.log") }

// LoadTexts reads the setting; none is off.
func LoadTexts() (TextsConfig, error) {
	var c TextsConfig
	b, err := os.ReadFile(TextsFile())
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(b, &c)
	return c, err
}

// SaveTexts writes the setting; the process running the bridge follows it within seconds.
func SaveTexts(c TextsConfig) error {
	if err := os.MkdirAll(paths.Root(), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	_, err := paths.WriteFile(TextsFile(), append(b, '\n'), 0o600)
	return err
}

// ---------- what the bridge keeps ----------

type textsState struct {
	To       string                  `json:"to"`       // the address the rest is about
	Row      int64                   `json:"row"`      // chat.db's messages read up to
	Numbers  map[string]int          `json:"numbers"`  // session (device/name) → its number in texts
	Seen     map[string]time.Time    `json:"seen"`     // session → when it was last seen
	Episodes map[string]*waitEpisode `json:"episodes"` // session → its wait for the person now
	Texted   map[string]time.Time    `json:"texted"`   // session → the last text about it (replies to it count a while)
	Prompts  []time.Time             `json:"prompts"`  // texts about sessions, the last hour (the cap)
	Sent     []stamp                 `json:"sent"`     // every text sent, the last hour
	Handled  []stamp                 `json:"handled"`  // replies acted on (copies of one come in more than once)
}

type waitEpisode struct {
	Since   time.Time `json:"since"`             // first seen waiting
	Seen    time.Time `json:"seen"`              // last seen waiting
	Closed  time.Time `json:"closed,omitzero"`   // stopped waiting (or gone)
	Message string    `json:"message,omitempty"` // what it asks
	Agent   string    `json:"agent,omitempty"`
	Texted  time.Time `json:"texted,omitzero"` // the text about it went
	Tried   time.Time `json:"tried,omitzero"`  // a text about it failed: tried again later
}

func (e *waitEpisode) open() bool { return e.Closed.IsZero() }

type stamp struct {
	At   time.Time `json:"at"`
	Hash string    `json:"hash"`
}

func textHash(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// ---------- what it works with (fakes in tests) ----------

// textIn is a message in the thread with the person's address.
type textIn struct {
	Row    int64
	At     time.Time
	FromMe bool
	Text   string
}

type textsInbox interface {
	// Last is the newest message's row in chat.db, any conversation.
	Last(ctx context.Context) (int64, error)
	// After are the messages in the thread with to, in rows after..upto.
	After(ctx context.Context, to string, after, upto int64) ([]textIn, error)
}

type textsDeps struct {
	now      func() time.Time
	sessions func(ctx context.Context) ([]engine.Session, error)
	inbox    textsInbox
	send     func(ctx context.Context, to, text string) error                    // a text to the person
	deliver  func(ctx context.Context, session, text string) error               // typed into a session, with Enter
	away     func(ctx context.Context, idle time.Duration) (bool, string, error) // the person is away from the Mac, and how so
	log      func(level, msg string)
}

type textsBridge struct {
	d     textsDeps
	st    textsState
	every time.Duration // sessions are looked at this often
	look  time.Time     // when they last were
	said  map[string]string
}

func newTextsBridge(d textsDeps, every time.Duration) *textsBridge {
	if every <= 0 {
		every = 15 * time.Second
	}
	b := &textsBridge{d: d, every: every, said: map[string]string{}}
	b.reset()
	return b
}

func (b *textsBridge) reset() {
	b.st = textsState{Numbers: map[string]int{}, Seen: map[string]time.Time{}, Episodes: map[string]*waitEpisode{}, Texted: map[string]time.Time{}}
}

func (b *textsBridge) load() {
	data, err := os.ReadFile(textsStateFile())
	if err != nil {
		return
	}
	var st textsState
	if json.Unmarshal(data, &st) != nil {
		return
	}
	b.reset()
	b.st.To, b.st.Row, b.st.Prompts, b.st.Sent, b.st.Handled = st.To, st.Row, st.Prompts, st.Sent, st.Handled
	for k, v := range st.Numbers {
		b.st.Numbers[k] = v
	}
	for k, v := range st.Seen {
		b.st.Seen[k] = v
	}
	for k, v := range st.Texted {
		b.st.Texted[k] = v
	}
	for k, v := range st.Episodes {
		if v != nil {
			b.st.Episodes[k] = v
		}
	}
}

func (b *textsBridge) save() {
	data, err := json.MarshalIndent(b.st, "", " ")
	if err != nil {
		return
	}
	os.MkdirAll(paths.State(), 0o700)
	paths.WriteFile(textsStateFile(), data, 0o600)
}

// logf tells the process's log, and keeps it in ~/.skybuild/logs/texts.log (never what the
// person wrote). once: the same thing about the same subject only when it changes.
func (b *textsBridge) logf(level, once, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if once != "" {
		if b.said[once] == msg {
			return
		}
		b.said[once] = msg
	}
	if b.d.log != nil {
		b.d.log(level, msg)
	}
	os.MkdirAll(paths.Logs(), 0o700)
	if f, err := os.OpenFile(textsLogFile(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintf(f, "%s %s %s\n", b.d.now().Format("2006-01-02 15:04:05"), level, msg)
		f.Close()
	}
}

func (b *textsBridge) quiet(once string) { delete(b.said, once) }

// ---------- one pass ----------

func (b *textsBridge) tick(ctx context.Context, cfg TextsConfig) {
	if b.st.To != cfg.To { // a new address: its thread is read from now on
		b.st.To, b.st.Row, b.st.Handled = cfg.To, 0, nil
	}
	now := b.d.now()
	if b.look.IsZero() || now.Sub(b.look) >= b.every {
		b.look = now
		b.lookAtSessions(ctx, cfg, now)
	}
	b.readReplies(ctx, cfg)
	b.prune(cfg, b.d.now())
	b.save()
}

func isAgent(s engine.Session) bool { return s.Agent != "" || s.Claude }

// number is a session's number in texts: short (the smallest free) and kept while it lives.
func (b *textsBridge) number(key string) int {
	if n := b.st.Numbers[key]; n > 0 {
		return n
	}
	used := map[int]bool{}
	for _, n := range b.st.Numbers {
		used[n] = true
	}
	n := 1
	for used[n] {
		n++
	}
	b.st.Numbers[key] = n
	return n
}

func (b *textsBridge) keyOf(n int) string {
	for k, x := range b.st.Numbers {
		if x == n {
			return k
		}
	}
	return ""
}

// lookAtSessions follows each session's waits, and texts about the ones that have waited long
// enough while the person is away.
func (b *textsBridge) lookAtSessions(ctx context.Context, cfg TextsConfig, now time.Time) {
	list, err := b.d.sessions(ctx)
	if err != nil {
		b.logf("warn", "sessions", "the sessions couldn't be read: %v", err)
		return
	}
	b.quiet("sessions")
	for _, s := range list {
		if !isAgent(s) || s.Stale { // stale: as last known, its device can't be read now
			continue
		}
		k := sessionKey(s)
		b.number(k)
		b.st.Seen[k] = now
		ep := b.st.Episodes[k]
		// Stopped at a usage limit: the rotation moves it to the next account, nobody's needed.
		if s.State != "waiting" || s.Limit != "" {
			if ep != nil && ep.open() {
				ep.Closed = now
			}
			continue
		}
		if ep == nil || !ep.open() {
			ep = &waitEpisode{Since: now}
			b.st.Episodes[k] = ep
		}
		ep.Seen, ep.Message, ep.Agent = now, s.Message, s.Agent
	}
	var due []string
	for k, ep := range b.st.Episodes {
		if !ep.open() {
			continue
		}
		if now.Sub(ep.Seen) > 10*time.Minute { // gone, or its device out of reach this long
			ep.Closed = now
			continue
		}
		if ep.Seen.Equal(now) && ep.Texted.IsZero() && now.Sub(ep.Since) >= cfg.Wait() && (ep.Tried.IsZero() || now.Sub(ep.Tried) >= 5*time.Minute) {
			due = append(due, k)
		}
	}
	if len(due) == 0 {
		return
	}
	sort.Slice(due, func(i, j int) bool { return b.st.Episodes[due[i]].Since.Before(b.st.Episodes[due[j]].Since) })
	away, how, err := b.d.away(ctx, cfg.Idle())
	if err != nil {
		b.logf("warn", "away", "can't tell whether the person is at the Mac (%v): no text", err)
		return
	}
	b.quiet("away")
	if !away {
		return
	}
	for _, k := range due {
		if within(b.st.Prompts, now, time.Hour) >= cfg.Cap() {
			b.logf("info", "cap", "%d texts in the last hour already (the most): %s waits without one", cfg.Cap(), k)
			return
		}
		b.quiet("cap")
		ep := b.st.Episodes[k]
		text := TextPrompt(k, b.number(k), ep.Message, ep.Agent)
		if err := b.text(ctx, cfg, text); err != nil {
			ep.Tried = now
			b.logf("warn", "send", "the text about %s didn't go: %v", k, err)
			continue
		}
		b.quiet("send")
		ep.Texted = now
		b.st.Texted[k] = now
		b.st.Prompts = append(b.st.Prompts, now)
		b.logf("info", "", "texted about %s (%d): waiting %s, %s", k, b.number(k), now.Sub(ep.Since).Round(time.Second), how)
	}
}

func within(list []time.Time, now time.Time, d time.Duration) int {
	n := 0
	for _, t := range list {
		if now.Sub(t) < d {
			n++
		}
	}
	return n
}

// text sends one, marked, to the person (and only to them), within the hard cap.
func (b *textsBridge) text(ctx context.Context, cfg TextsConfig, text string) error {
	if !strings.HasPrefix(text, TextMark) {
		text = TextMark + " " + text
	}
	now := b.d.now()
	n := 0
	for _, s := range b.st.Sent {
		if now.Sub(s.At) < time.Hour {
			n++
		}
	}
	if n >= cfg.hardCap() {
		return fmt.Errorf("%d texts in the last hour already", n)
	}
	if err := b.d.send(ctx, cfg.To, text); err != nil {
		return err
	}
	b.st.Sent = append(b.st.Sent, stamp{At: now, Hash: textHash(text)})
	return nil
}

// TextPrompt is the text about a session that needs the person.
func TextPrompt(key string, n int, message, agent string) string {
	what := clipText(message, 280)
	if what == "" {
		name := engine.AgentName(agent)
		if name == "" {
			name = "Claude"
		}
		what = name + " is waiting for you"
	}
	if r, _ := utf8.DecodeLastRuneInString(what); !strings.ContainsRune(".?!…", r) {
		what += "."
	}
	return fmt.Sprintf("%s %s needs you: %s Reply \"%d <your answer>\"", TextMark, key, what, n)
}

// clipText is s on one line, at most n characters.
func clipText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return strings.TrimSpace(string(r[:n-1])) + "…"
	}
	return s
}

// ---------- replies ----------

func (b *textsBridge) readReplies(ctx context.Context, cfg TextsConfig) {
	last, err := b.d.inbox.Last(ctx)
	if err != nil {
		b.logf("warn", "inbox", "Messages couldn't be read: %v", err)
		return
	}
	b.quiet("inbox")
	if b.st.Row == 0 || last < b.st.Row { // the start (or a new chat.db): from now on
		b.st.Row = last
		return
	}
	if last == b.st.Row {
		return
	}
	list, err := b.d.inbox.After(ctx, cfg.To, b.st.Row, last)
	if err != nil {
		b.logf("warn", "inbox", "Messages couldn't be read: %v", err)
		return
	}
	b.st.Row = last
	for _, m := range list {
		b.reply(ctx, cfg, m)
	}
}

var numbered = regexp.MustCompile(`^#?(\d{1,3})\s*[:.)\-,]?\s+(\S[\s\S]*)$`)

// splitNumber reads "<n> <answer>".
func splitNumber(t string) (int, string, bool) {
	m := numbered.FindStringSubmatch(t)
	if m == nil {
		return 0, "", false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0, "", false
	}
	return n, strings.TrimSpace(m[2]), true
}

// seenBefore: the same text within a few seconds of one already acted on (Messages keeps a
// note-to-self message several times: as sent, as received, and copies from iCloud).
func seenBefore(list []stamp, hash string, at time.Time) bool {
	for _, s := range list {
		if s.Hash == hash && s.At.Sub(at).Abs() <= 15*time.Second {
			return true
		}
	}
	return false
}

func (b *textsBridge) reply(ctx context.Context, cfg TextsConfig, m textIn) {
	t := strings.TrimSpace(m.Text)
	if t == "" || strings.HasPrefix(t, TextMark) {
		return // nothing, or the bridge's own text
	}
	hash := textHash(t)
	for _, s := range b.st.Sent {
		if s.Hash == hash || s.Hash == textHash(TextMark+" "+t) {
			return // the bridge's own, its mark lost on the way
		}
	}
	if seenBefore(b.st.Handled, hash, m.At) {
		return
	}
	now := b.d.now()
	window := cfg.Window()
	asked := false // anything texted about lately: else the thread is the person's notes to self
	for _, at := range b.st.Texted {
		if now.Sub(at) <= window {
			asked = true
		}
	}
	if !asked {
		return
	}
	// "<n> <answer>" goes to session n when it was texted about lately, waiting or not (Claude
	// takes it as its next message); never to a session that wasn't.
	if n, answer, ok := splitNumber(t); ok {
		if k := b.keyOf(n); k != "" {
			b.st.Handled = append(b.st.Handled, stamp{At: m.At, Hash: hash})
			if at, ok := b.st.Texted[k]; ok && now.Sub(at) <= window {
				b.answer(ctx, cfg, k, n, answer)
				return
			}
			b.textBack(ctx, cfg, fmt.Sprintf("%s %d (%s) hasn't asked you anything lately, so that wasn't sent.", TextMark, n, k))
			return
		}
	}
	// Anything else answers the latest text about a session still waiting.
	var key string
	var ep *waitEpisode
	for k, e := range b.st.Episodes {
		// A reply from before the text isn't to it (a minute's slack: the phone's clock).
		if !e.open() || e.Texted.IsZero() || now.Sub(e.Texted) > window || m.At.Before(e.Texted.Add(-time.Minute)) {
			continue
		}
		if ep == nil || e.Texted.After(ep.Texted) {
			key, ep = k, e
		}
	}
	b.st.Handled = append(b.st.Handled, stamp{At: m.At, Hash: hash})
	if ep == nil {
		b.logf("info", "", "a reply with nothing waiting: not sent anywhere")
		b.textBack(ctx, cfg, TextMark+" Nothing is waiting for an answer now, so that wasn't sent anywhere.")
		return
	}
	b.answer(ctx, cfg, key, b.number(key), t)
}

func (b *textsBridge) textBack(ctx context.Context, cfg TextsConfig, text string) {
	if err := b.text(ctx, cfg, text); err != nil {
		b.logf("warn", "", "the answer to a reply didn't go: %v", err)
	}
}

func (b *textsBridge) answer(ctx context.Context, cfg TextsConfig, key string, n int, answer string) {
	label := fmt.Sprintf("%d (%s)", n, key)
	if err := b.d.deliver(ctx, key, answer); err != nil {
		b.logf("warn", "", "a reply for %s couldn't be typed in: %v", key, err)
		b.textBack(ctx, cfg, fmt.Sprintf("%s Couldn't send that to %s: %s", TextMark, label, clipText(err.Error(), 200)))
		return
	}
	b.logf("info", "", "a reply went into %s (%d)", key, n)
	b.textBack(ctx, cfg, fmt.Sprintf("%s Sent to %s.", TextMark, label))
}

func (b *textsBridge) prune(cfg TextsConfig, now time.Time) {
	keep := func(list []stamp, d time.Duration) []stamp {
		var out []stamp
		for _, s := range list {
			if now.Sub(s.At) < d {
				out = append(out, s)
			}
		}
		return out
	}
	b.st.Sent = keep(b.st.Sent, time.Hour)
	b.st.Handled = keep(b.st.Handled, 2*time.Hour)
	var p []time.Time
	for _, t := range b.st.Prompts {
		if now.Sub(t) < time.Hour {
			p = append(p, t)
		}
	}
	b.st.Prompts = p
	for k, e := range b.st.Episodes {
		if !e.open() {
			delete(b.st.Episodes, k)
		}
	}
	for k, t := range b.st.Texted {
		if now.Sub(t) > cfg.Window() {
			delete(b.st.Texted, k)
		}
	}
	for k, t := range b.st.Seen {
		if now.Sub(t) > 7*24*time.Hour && b.st.Episodes[k] == nil && b.st.Texted[k].IsZero() {
			delete(b.st.Seen, k)
			delete(b.st.Numbers, k)
		}
	}
	for k := range b.st.Numbers {
		if _, ok := b.st.Seen[k]; !ok {
			delete(b.st.Numbers, k)
		}
	}
}

// ---------- one process runs it ----------

type textsRunner struct {
	PID   int       `json:"pid"`
	By    string    `json:"by"`
	Since time.Time `json:"since"`
}

// runTexts runs the bridge while ctx lasts: whenever texts are on and no other process on the
// Mac runs it (the lock is held while it does; the system lets go of it if this one dies).
func runTexts(ctx context.Context, b *textsBridge, by string, every time.Duration) {
	os.MkdirAll(paths.State(), 0o700)
	lock := flock.New(textsLockFile())
	held := false
	let := func() {
		os.Remove(textsRunnerFile())
		lock.Unlock()
		held = false
	}
	defer func() {
		if held {
			let()
		}
	}()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		cfg, err := LoadTexts()
		switch {
		case err == nil && cfg.On && cfg.To != "":
			if !held {
				if ok, _ := lock.TryLock(); ok {
					held = true
					b.load()
					b.look = time.Time{}
					data, _ := json.Marshal(textsRunner{PID: os.Getpid(), By: by, Since: b.d.now()})
					paths.WriteFile(textsRunnerFile(), data, 0o600)
					b.logf("info", "", "texts on: %s sends them", by)
				}
			}
			if held {
				b.tick(ctx, cfg)
			}
		case held:
			b.logf("info", "", "texts off")
			let()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---------- status ----------

// TextsStatus is how texts are doing, for sky texts status.
type TextsStatus struct {
	TextsConfig
	Running  bool          `json:"running"`         // a process on the Mac runs the bridge
	By       string        `json:"by,omitempty"`    // which: Lungo or sky ws run
	PID      int           `json:"pid,omitempty"`   //
	Since    time.Time     `json:"since,omitzero"`  // since when
	Sessions []TextSession `json:"sessions"`        // sessions waiting now, or texted about lately
	LastHour int           `json:"texts_last_hour"` // texts about sessions in the last hour
}

// TextSession is a session the bridge follows.
type TextSession struct {
	Number  int       `json:"number"`
	Session string    `json:"session"`
	Waiting bool      `json:"waiting"`
	Since   time.Time `json:"since,omitzero"`
	Texted  time.Time `json:"texted,omitzero"`
	Message string    `json:"message,omitempty"`
}

// TextsNow reads the setting, whether a process runs it, and what it keeps.
func TextsNow() (TextsStatus, error) {
	cfg, err := LoadTexts()
	st := TextsStatus{TextsConfig: cfg, Sessions: []TextSession{}}
	if err != nil {
		return st, err
	}
	os.MkdirAll(paths.State(), 0o700)
	lock := flock.New(textsLockFile())
	if ok, _ := lock.TryLock(); ok {
		lock.Unlock()
	} else {
		st.Running = true
		var r textsRunner
		if data, err := os.ReadFile(textsRunnerFile()); err == nil && json.Unmarshal(data, &r) == nil {
			st.By, st.PID, st.Since = r.By, r.PID, r.Since
		}
	}
	var s textsState
	if data, err := os.ReadFile(textsStateFile()); err == nil && json.Unmarshal(data, &s) == nil {
		now := time.Now()
		st.LastHour = within(s.Prompts, now, time.Hour)
		for k, e := range s.Episodes {
			if e == nil || !e.open() {
				continue
			}
			st.Sessions = append(st.Sessions, TextSession{Number: s.Numbers[k], Session: k, Waiting: true, Since: e.Since, Texted: s.Texted[k], Message: e.Message})
		}
		for k, at := range s.Texted {
			if e := s.Episodes[k]; e == nil || !e.open() {
				st.Sessions = append(st.Sessions, TextSession{Number: s.Numbers[k], Session: k, Texted: at})
			}
		}
		sort.Slice(st.Sessions, func(i, j int) bool { return st.Sessions[i].Number < st.Sessions[j].Number })
	}
	return st, nil
}
