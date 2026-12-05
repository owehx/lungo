package control

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"skybuild/internal/engine"
)

// Every part of the texts bridge that reaches outside is a fake here: nothing is ever sent,
// read from Messages, typed into a session or asked of the Mac.

type fakeInbox struct {
	mu    sync.Mutex
	rows  []textIn
	last  int64
	reads int
}

func (f *fakeInbox) Last(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.last, nil
}

func (f *fakeInbox) After(_ context.Context, _ string, after, upto int64) ([]textIn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []textIn
	for _, r := range f.rows {
		if r.Row > after && r.Row <= upto {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeInbox) add(at time.Time, fromMe bool, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last++
	f.rows = append(f.rows, textIn{Row: f.last, At: at, FromMe: fromMe, Text: text})
}

type sentText struct{ to, text string }

type world struct {
	t         *testing.T
	now       time.Time
	sessions  []engine.Session
	away      bool
	sent      []sentText
	delivered []sentText // session, text
	inbox     *fakeInbox
	failSend  error
	failType  error
	b         *textsBridge
	cfg       TextsConfig
}

const me = "me@example.invalid"

func newWorld(t *testing.T) *world {
	t.Setenv("SKYBUILD_HOME", t.TempDir())
	w := &world{t: t, now: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), inbox: &fakeInbox{last: 500}, away: true}
	w.cfg = TextsConfig{On: true, To: me}
	w.b = newTextsBridge(w.deps(), time.Second)
	return w
}

func (w *world) deps() textsDeps {
	return textsDeps{
		now:      func() time.Time { return w.now },
		sessions: func(context.Context) ([]engine.Session, error) { return w.sessions, nil },
		inbox:    w.inbox,
		send: func(_ context.Context, to, text string) error {
			if w.failSend != nil {
				return w.failSend
			}
			w.sent = append(w.sent, sentText{to, text})
			// Messages shows a text to one's own address again: as sent, as received, and a
			// copy through iCloud a little later.
			w.inbox.add(w.now, true, text)
			w.inbox.add(w.now.Add(time.Second), false, text)
			return nil
		},
		deliver: func(_ context.Context, session, text string) error {
			if w.failType != nil {
				return w.failType
			}
			w.delivered = append(w.delivered, sentText{session, text})
			return nil
		},
		away: func(context.Context, time.Duration) (bool, string, error) {
			if w.away {
				return true, "the screen is locked", nil
			}
			return false, "", nil
		},
	}
}

// at moves the clock on and runs one pass.
func (w *world) at(d time.Duration) {
	w.now = w.now.Add(d)
	w.b.tick(context.Background(), w.cfg)
}

func (w *world) reply(text string) {
	w.inbox.add(w.now, false, text)
	w.inbox.add(w.now.Add(time.Second), true, text) // the phone's own copy, through iCloud
}

func claude(machine, name, state, msg string) engine.Session {
	return engine.Session{Machine: machine, Name: name, Claude: true, Agent: "claude", State: state, Message: msg}
}

func (w *world) texts() []string {
	var out []string
	for _, s := range w.sent {
		if s.to != me {
			w.t.Fatalf("a text to %q: only ever to the person's own address", s.to)
		}
		out = append(out, s.text)
	}
	return out
}

func TestTextsAfterWaitingWhileAway(t *testing.T) {
	w := newWorld(t)
	w.sessions = []engine.Session{
		claude("heaven", "claude-rubi-2", "waiting", "Claude needs your permission to use Bash"),
		claude(engine.LocalMachine, "claude-web", "working", ""),
		{Machine: "heaven", Name: "shell-home", Command: "zsh"},
	}
	w.at(0)
	w.at(time.Minute)
	if len(w.sent) != 0 {
		t.Fatalf("texted before two minutes: %q", w.texts())
	}
	w.at(time.Minute)
	want := `🤖 heaven/claude-rubi-2 needs you: Claude needs your permission to use Bash. Reply "1 <your answer>"`
	if got := w.texts(); len(got) != 1 || got[0] != want {
		t.Fatalf("texts %q\nwant %q", got, want)
	}
	for range 10 { // one text a wait, however long it waits
		w.at(time.Minute)
	}
	if len(w.sent) != 1 {
		t.Fatalf("%d texts for one wait", len(w.sent))
	}
	if len(w.delivered) != 0 {
		t.Fatalf("its own text was read back as a reply: %v", w.delivered)
	}
	// It goes on, then waits again: a new wait, a new text (two minutes on).
	w.sessions[0].State = "working"
	w.at(time.Second)
	w.sessions[0].State, w.sessions[0].Message = "waiting", "Which approach?"
	w.at(time.Second)
	w.at(time.Minute)
	if len(w.sent) != 1 {
		t.Fatal("texted again before two minutes")
	}
	w.at(time.Minute)
	if got := w.texts(); len(got) != 2 || got[1] != `🤖 heaven/claude-rubi-2 needs you: Which approach? Reply "1 <your answer>"` {
		t.Fatalf("texts %q", got)
	}
	// The Mac's own sessions are "mac/…", numbered after the others.
	if n := w.b.st.Numbers["mac/claude-web"]; n != 2 {
		t.Fatalf("mac/claude-web is %d", n)
	}
}

func TestTextsOnlyWhenAway(t *testing.T) {
	w := newWorld(t)
	w.away = false
	w.sessions = []engine.Session{claude("heaven", "claude-a", "waiting", "")}
	w.at(0)
	w.at(5 * time.Minute)
	if len(w.sent) != 0 {
		t.Fatal("texted while the person is at the Mac")
	}
	w.away = true
	w.at(time.Second)
	if got := w.texts(); len(got) != 1 || got[0] != `🤖 heaven/claude-a needs you: Claude is waiting for you. Reply "1 <your answer>"` {
		t.Fatalf("texts %q", got)
	}
}

func TestTextsSkipLimitsStaleAndShells(t *testing.T) {
	w := newWorld(t)
	limited := claude("heaven", "claude-a", "waiting", "Claude hit a usage limit")
	limited.Limit = "You've hit your limit"
	stale := claude("heaven", "claude-b", "waiting", "x")
	stale.Stale = true
	w.sessions = []engine.Session{limited, stale, {Machine: "heaven", Name: "run-x", State: "waiting"}}
	w.at(0)
	w.at(10 * time.Minute)
	if len(w.sent) != 0 {
		t.Fatalf("texts %q", w.texts())
	}
}

func TestTextsHourlyCap(t *testing.T) {
	w := newWorld(t)
	w.cfg.PerHour = 2
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		w.sessions = append(w.sessions, claude("heaven", "claude-"+n, "waiting", ""))
	}
	w.at(0)
	w.at(3 * time.Minute)
	w.at(time.Minute)
	if len(w.sent) != 2 {
		t.Fatalf("%d texts, cap 2", len(w.sent))
	}
	w.at(time.Hour)
	if len(w.sent) != 4 {
		t.Fatalf("%d texts after an hour", len(w.sent))
	}
}

func TestTextsSendFailsTriesLater(t *testing.T) {
	w := newWorld(t)
	w.sessions = []engine.Session{claude("heaven", "claude-a", "waiting", "")}
	w.failSend = errors.New("not authorized")
	w.at(0)
	w.at(2 * time.Minute)
	w.failSend = nil
	w.at(time.Minute)
	if len(w.sent) != 0 {
		t.Fatal("tried again at once")
	}
	w.at(5 * time.Minute)
	if len(w.sent) != 1 {
		t.Fatalf("%d texts after it works again", len(w.sent))
	}
}

// prompted: two sessions waiting and texted about, a minute apart.
func prompted(t *testing.T) *world {
	w := newWorld(t)
	w.sessions = []engine.Session{claude("heaven", "claude-rubi-2", "waiting", "Allow Bash?")}
	w.at(0)
	w.at(2 * time.Minute)
	w.sessions = append(w.sessions, claude(engine.LocalMachine, "claude-web", "waiting", "Pick one"))
	w.at(time.Second)
	w.at(2 * time.Minute)
	if len(w.sent) != 2 {
		t.Fatalf("set up: %q", w.texts())
	}
	w.sent = nil
	return w
}

func TestTextsNumberedReply(t *testing.T) {
	w := prompted(t)
	w.reply("1 yes, go ahead")
	w.at(time.Second)
	w.at(time.Second)
	if len(w.delivered) != 1 || w.delivered[0] != (sentText{"heaven/claude-rubi-2", "yes, go ahead"}) {
		t.Fatalf("delivered %v", w.delivered)
	}
	if got := w.texts(); len(got) != 1 || got[0] != "🤖 Sent to 1 (heaven/claude-rubi-2)." {
		t.Fatalf("texts %q", got)
	}
	// A copy of the same reply that comes in later (iCloud) isn't a second one.
	w.inbox.add(w.now.Add(-2*time.Second), false, "1 yes, go ahead")
	w.at(time.Second)
	if len(w.delivered) != 1 {
		t.Fatalf("delivered %v", w.delivered)
	}
}

func TestTextsPlainReplyGoesToLatest(t *testing.T) {
	w := prompted(t)
	w.reply("the second one")
	w.at(time.Second)
	if len(w.delivered) != 1 || w.delivered[0] != (sentText{"mac/claude-web", "the second one"}) {
		t.Fatalf("delivered %v", w.delivered)
	}
	if got := w.texts(); len(got) != 1 || got[0] != "🤖 Sent to 2 (mac/claude-web)." {
		t.Fatalf("texts %q", got)
	}
	// Its wait over, a plain reply goes to the one still waiting.
	w.sessions[1].State = "working"
	w.at(2 * time.Second)
	w.reply("yes")
	w.at(time.Second)
	if len(w.delivered) != 2 || w.delivered[1] != (sentText{"heaven/claude-rubi-2", "yes"}) {
		t.Fatalf("delivered %v", w.delivered)
	}
}

func TestTextsNothingWaiting(t *testing.T) {
	w := prompted(t)
	for i := range w.sessions {
		w.sessions[i].State = "working"
	}
	w.at(2 * time.Second)
	w.reply("ok")
	w.at(time.Second)
	if len(w.delivered) != 0 {
		t.Fatalf("delivered %v", w.delivered)
	}
	if got := w.texts(); len(got) != 1 || got[0] != "🤖 Nothing is waiting for an answer now, so that wasn't sent anywhere." {
		t.Fatalf("texts %q", got)
	}
	// Numbered, to a session texted about lately: it goes (Claude takes it as its next message).
	w.reply("1 and run the tests too")
	w.at(time.Second)
	if len(w.delivered) != 1 || w.delivered[0] != (sentText{"heaven/claude-rubi-2", "and run the tests too"}) {
		t.Fatalf("delivered %v", w.delivered)
	}
}

func TestTextsNotesToSelfIgnored(t *testing.T) {
	w := newWorld(t)
	w.sessions = []engine.Session{claude("heaven", "claude-a", "working", "")}
	w.at(0)
	w.reply("1 eggs, milk")
	w.reply("call the bank")
	w.at(time.Second)
	if len(w.delivered) != 0 || len(w.sent) != 0 {
		t.Fatalf("a note to self acted on: delivered %v, texts %q", w.delivered, w.texts())
	}
	// Long after a text (past the reply window), the same.
	w = prompted(t)
	w.at(2 * time.Hour)
	w.reply("2 groceries")
	w.reply("dentist at 3")
	w.at(time.Second)
	if len(w.delivered) != 0 || len(w.sent) != 0 {
		t.Fatalf("a note to self acted on: delivered %v, texts %q", w.delivered, w.texts())
	}
}

func TestTextsNumberNotTextedAbout(t *testing.T) {
	w := prompted(t)
	w.sessions = append(w.sessions, claude("heaven", "claude-c", "working", ""))
	w.at(time.Second)
	w.reply("3 stop")
	w.at(time.Second)
	if len(w.delivered) != 0 {
		t.Fatalf("typed into a session nobody texted about: %v", w.delivered)
	}
	if got := w.texts(); len(got) != 1 || got[0] != "🤖 3 (heaven/claude-c) hasn't asked you anything lately, so that wasn't sent." {
		t.Fatalf("texts %q", got)
	}
	// A number that's no session's: the whole text is a plain answer.
	w.reply("42 is fine")
	w.at(time.Second)
	if len(w.delivered) != 1 || w.delivered[0] != (sentText{"mac/claude-web", "42 is fine"}) {
		t.Fatalf("delivered %v", w.delivered)
	}
}

func TestTextsReplyCantBeTyped(t *testing.T) {
	w := prompted(t)
	w.failType = errors.New("there's no session \"heaven/claude-rubi-2\"")
	w.reply("1 yes")
	w.at(time.Second)
	if got := w.texts(); len(got) != 1 || !strings.HasPrefix(got[0], "🤖 Couldn't send that to 1 (heaven/claude-rubi-2): there's no session") {
		t.Fatalf("texts %q", got)
	}
}

func TestTextsHistoryNotReplayed(t *testing.T) {
	w := newWorld(t)
	w.inbox.add(w.now.Add(-time.Minute), false, "1 yes") // before the bridge started
	w.b.st.Texted["heaven/claude-a"] = w.now
	w.b.st.Numbers["heaven/claude-a"] = 1
	w.b.st.Seen["heaven/claude-a"] = w.now
	w.at(0)
	w.at(time.Second)
	if len(w.delivered) != 0 {
		t.Fatalf("an old message was read as a reply: %v", w.delivered)
	}
}

func TestTextsMarkLostStillOwn(t *testing.T) {
	w := prompted(t)
	w.inbox.add(w.now, false, strings.TrimPrefix(`🤖 heaven/claude-rubi-2 needs you: Allow Bash? Reply "1 <your answer>"`, "🤖 "))
	w.at(time.Second)
	if len(w.delivered) != 0 {
		t.Fatalf("its own text, without the mark, was read as a reply: %v", w.delivered)
	}
}

func TestTextsHardCap(t *testing.T) {
	w := prompted(t)
	for i := range 40 {
		w.reply("1 again " + strings.Repeat("x", i+1))
		w.at(20 * time.Second)
	}
	if n := len(w.sent); n+2 > w.cfg.hardCap() { // the two prompts count too
		t.Fatalf("%d texts in an hour, hard cap %d", n+2, w.cfg.hardCap())
	}
	if len(w.delivered) != 40 {
		t.Fatalf("delivered %d of 40", len(w.delivered))
	}
}

func TestTextsStateKeptAndNumbersStable(t *testing.T) {
	w := prompted(t)
	w.b.save()
	b2 := newTextsBridge(w.deps(), time.Second)
	b2.load()
	if b2.st.Numbers["heaven/claude-rubi-2"] != 1 || b2.st.Numbers["mac/claude-web"] != 2 {
		t.Fatalf("numbers %v", b2.st.Numbers)
	}
	w.b = b2
	w.at(time.Minute) // still waiting: no second text after a restart
	if len(w.sent) != 0 {
		t.Fatalf("texted again after a restart: %q", w.texts())
	}
	// A gone session's number is free again after a week; the others keep theirs.
	w.sessions = w.sessions[1:]
	w.at(8 * 24 * time.Hour)
	w.sessions = append(w.sessions, claude("heaven", "claude-new", "working", ""))
	w.at(time.Second)
	if w.b.st.Numbers["heaven/claude-new"] != 1 || w.b.st.Numbers["mac/claude-web"] != 2 {
		t.Fatalf("numbers %v", w.b.st.Numbers)
	}
}

func TestSplitNumber(t *testing.T) {
	for _, c := range []struct {
		in     string
		n      int
		answer string
		ok     bool
	}{
		{"2 yes", 2, "yes", true},
		{"2: yes please", 2, "yes please", true},
		{"#12) do it\nand more", 12, "do it\nand more", true},
		{"2.5 hours", 0, "", false},
		{"2yes", 0, "", false},
		{"2", 0, "", false},
		{"yes", 0, "", false},
		{"1234 x", 0, "", false},
	} {
		n, a, ok := splitNumber(c.in)
		if n != c.n || a != c.answer || ok != c.ok {
			t.Errorf("%q: %d %q %v", c.in, n, a, ok)
		}
	}
}

func TestTextPrompt(t *testing.T) {
	if got := TextPrompt("heaven/x", 3, "Pick:\n  one   or two?", "claude"); got != `🤖 heaven/x needs you: Pick: one or two? Reply "3 <your answer>"` {
		t.Fatal(got)
	}
	if got := TextPrompt("mac/x", 1, "", "codex"); !strings.Contains(got, "needs you: Codex is waiting for you. Reply") {
		t.Fatal(got)
	}
	long := TextPrompt("mac/x", 1, strings.Repeat("é", 400), "claude")
	if !strings.Contains(long, "é… Reply") || strings.Count(long, "é") != 279 {
		t.Fatal(long)
	}
}

func TestAwayFrom(t *testing.T) {
	root := `    "IOConsoleLocked" = No` + "\n"
	hid := `      "HIDIdleTime" = 87738833` + "\n"
	if away, _, err := awayFrom(root, hid, 2*time.Minute); away || err != nil {
		t.Fatal("away after 0.09s idle", err)
	}
	if away, how, _ := awayFrom(root, `"HIDIdleTime" = 180000000000`, 2*time.Minute); !away || how != "the Mac untouched for 3m0s" {
		t.Fatal(how)
	}
	if away, how, _ := awayFrom(`"IOConsoleLocked" = Yes`, hid, 2*time.Minute); !away || how != "the screen is locked" {
		t.Fatal(how)
	}
	if away, _, _ := awayFrom(`"IOConsoleUsers" = ({"CGSSessionScreenIsLocked"=Yes,"kCGSSessionOnConsoleKey"=Yes})`, hid, 2*time.Minute); !away {
		t.Fatal("locked in IOConsoleUsers")
	}
	if _, _, err := awayFrom(root, "", 2*time.Minute); err == nil {
		t.Fatal("no idle time: should say so")
	}
}

// One process on the Mac runs it, and only while it's on.
func TestTextsOneRunner(t *testing.T) {
	t.Setenv("SKYBUILD_HOME", t.TempDir())
	var looks [2]atomic.Int32
	bridge := func(i int) *textsBridge {
		return newTextsBridge(textsDeps{
			now: time.Now,
			sessions: func(context.Context) ([]engine.Session, error) {
				looks[i].Add(1)
				return nil, nil
			},
			inbox:   &fakeInbox{},
			send:    func(context.Context, string, string) error { t.Error("sent a text"); return nil },
			deliver: func(context.Context, string, string) error { t.Error("typed into a session"); return nil },
			away:    func(context.Context, time.Duration) (bool, string, error) { return true, "", nil },
		}, time.Millisecond)
	}
	ctx0, stop0 := context.WithCancel(context.Background())
	ctx1, stop1 := context.WithCancel(context.Background())
	defer stop1()
	done0 := make(chan struct{})
	go func() { runTexts(ctx0, bridge(0), "Lungo", 5*time.Millisecond); close(done0) }()
	go runTexts(ctx1, bridge(1), "sky ws run", 5*time.Millisecond)

	time.Sleep(60 * time.Millisecond)
	if looks[0].Load()+looks[1].Load() != 0 {
		t.Fatal("ran while off")
	}
	if st, _ := TextsNow(); st.Running {
		t.Fatal("status says it runs while off")
	}
	if err := SaveTexts(TextsConfig{On: true, To: me}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for looks[0].Load()+looks[1].Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	a, b := looks[0].Load(), looks[1].Load()
	if (a == 0) == (b == 0) {
		t.Fatalf("both or neither ran it: %d, %d", a, b)
	}
	st, _ := TextsNow()
	if !st.Running || st.PID != os.Getpid() || (st.By != "Lungo" && st.By != "sky ws run") {
		t.Fatalf("status %+v", st)
	}
	// The one running it ends: the other takes over.
	first, other := 0, 1
	if a == 0 {
		first, other = 1, 0
	}
	if first == 0 {
		stop0()
		<-done0
	} else {
		stop1()
	}
	before := looks[other].Load()
	deadline = time.Now().Add(2 * time.Second)
	for looks[other].Load() == before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if looks[other].Load() == before {
		t.Fatal("the other process didn't take over")
	}
	// Off: it lets go.
	if err := SaveTexts(TextsConfig{On: false, To: me}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st, _ := TextsNow(); !st.Running {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st, _ := TextsNow(); st.Running {
		t.Fatal("still held after texts went off")
	}
	stop0()
}

// SKY_LIVE_MESSAGES=1: reads the note-to-self thread of the person's most used own address
// from the Mac's chat.db (read-only; nothing is sent) and prints only counts.
func TestTextsInboxLive(t *testing.T) {
	if os.Getenv("SKY_LIVE_MESSAGES") == "" {
		t.Skip("SKY_LIVE_MESSAGES=1 to run")
	}
	ctx := context.Background()
	var mine []struct {
		A string `json:"a"`
	}
	if err := query(ctx, chatDB(), `select destination_caller_id a from message where is_from_me = 1 and coalesce(destination_caller_id,'') <> '' group by 1 order by count(*) desc limit 1;`, &mine); err != nil || len(mine) == 0 {
		t.Fatalf("own address: %v", err)
	}
	addr, own, err := TextsHandle(ctx, mine[0].A)
	if err != nil || !own {
		t.Fatalf("TextsHandle: own=%v err=%v", own, err)
	}
	var in chatInbox
	last, err := in.Last(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rows, err := in.After(ctx, addr, 0, last)
	if err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	fromMe, empty, marked := 0, 0, 0
	groups := map[string]int{}
	for _, r := range rows {
		if r.FromMe {
			fromMe++
		}
		if r.Text == "" {
			empty++
		}
		if strings.HasPrefix(r.Text, TextMark) {
			marked++
		}
		groups[textHash(r.Text)+r.At.Truncate(time.Minute).String()]++
	}
	multi := 0
	for _, n := range groups {
		if n > 1 {
			multi++
		}
	}
	t.Logf("self thread: %d rows (%d from me, %d without text, %d marked), %d distinct messages, %d kept more than once; read in %s",
		len(rows), fromMe, empty, marked, len(groups), multi, took.Round(time.Millisecond))
	start = time.Now()
	if _, err := in.After(ctx, addr, last-2000, last); err != nil {
		t.Fatal(err)
	}
	t.Logf("a poll over the last 2000 rows: %s", time.Since(start).Round(time.Millisecond))
}
