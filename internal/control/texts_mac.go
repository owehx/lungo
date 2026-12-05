package control

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"skybuild/internal/engine"
)

// The texts bridge's real parts on the Mac: Messages (chat.db read-only, sends through the
// Messages app), whether the person is at the Mac (ioreg), and session_send.

// TextsOptions say how a process runs the bridge.
type TextsOptions struct {
	By string // who runs it, for sky texts status ("Lungo", "sky ws run")
	// Sessions are every device's sessions as the process knows them (Lungo: what it shows).
	// nil: looked up here, every Every.
	Sessions func(ctx context.Context) ([]engine.Session, error)
	Every    time.Duration // sessions looked at this often (default 15s)
	Log      func(level, msg string)
}

// RunTexts runs the texts bridge while ctx lasts: when texts are on (sky texts on), and no
// other process on this Mac runs it. Off, it only reads the setting every few seconds.
func (c *Control) RunTexts(ctx context.Context, o TextsOptions) {
	if runtime.GOOS != "darwin" {
		return
	}
	sessions := o.Sessions
	if sessions == nil {
		sessions = func(ctx context.Context) ([]engine.Session, error) {
			sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			list, _ := c.allSessions(sctx) // a device that can't be read keeps its waits (see lookAtSessions)
			return list, nil
		}
	}
	d := textsDeps{
		now:      time.Now,
		sessions: sessions,
		inbox:    chatInbox{},
		send:     sendText,
		deliver: func(ctx context.Context, session, text string) error {
			_, err := c.sessionSend(ctx, Caller{}, args{Session: session, Text: text})
			return err
		},
		away: macAway,
		log:  o.Log,
	}
	runTexts(ctx, newTextsBridge(d, o.Every), firstNonEmpty(o.By, "sky"), 4*time.Second)
}

// ---------- Messages ----------

type chatInbox struct{}

func (chatInbox) Last(ctx context.Context) (int64, error) {
	var rows []struct {
		N int64 `json:"n"`
	}
	if err := query(ctx, chatDB(), `select coalesce(max(ROWID), 0) n from message;`, &rows); err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rows[0].N, nil
}

// After reads the 1:1 thread with the address, both ways: with the person's own address
// Messages keeps what their phone sent as "from me" (a copy through iCloud) as often as "from
// them". Reactions, edits and system rows aren't replies.
func (chatInbox) After(ctx context.Context, to string, after, upto int64) ([]textIn, error) {
	var rows []struct {
		ID   int64  `json:"id"`
		Date int64  `json:"date"`
		Me   int    `json:"me"`
		Text string `json:"text"`
		Body string `json:"body"`
	}
	addr := sqlString(strings.ToLower(to))
	err := query(ctx, chatDB(), `select m.ROWID id, m.date date, m.is_from_me me, coalesce(m.text,'') text,
  case when m.text is null or m.text = '' then coalesce(hex(m.attributedBody),'') else '' end body
from message m
join chat_message_join j on j.message_id = m.ROWID
join chat c on c.ROWID = j.chat_id
where m.ROWID > `+fmt.Sprint(after)+` and m.ROWID <= `+fmt.Sprint(upto)+` and c.style = 45
  and (lower(c.chat_identifier) = `+addr+` or c.ROWID in (select chj.chat_id from chat_handle_join chj join handle h on h.ROWID = chj.handle_id where lower(h.id) = `+addr+`))
  and m.item_type = 0 and m.associated_message_type = 0 and m.is_system_message = 0
group by m.ROWID order by m.ROWID limit 500;`, &rows)
	if err != nil {
		return nil, err
	}
	out := make([]textIn, 0, len(rows))
	for _, r := range rows {
		t := r.Text
		if strings.TrimSpace(t) == "" {
			t = bodyText(r.Body)
		}
		t = strings.TrimSpace(strings.ReplaceAll(t, "￼", ""))
		out = append(out, textIn{Row: r.ID, At: appleTime(r.Date), FromMe: r.Me == 1, Text: t})
	}
	return out, nil
}

// sendText sends one iMessage to the address through the Messages app.
func sendText(ctx context.Context, to, text string) error {
	if err := onMac(); err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(sctx, "/usr/bin/osascript", "-", to, text, "iMessage")
	cmd.Stdin = strings.NewReader(sendScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "-1743") || strings.Contains(msg, "Not authorized") {
			return errors.New("the Mac won't let this control Messages: allow it in System Settings → Privacy & Security → Automation")
		}
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("Messages couldn't send it: %s", lastLine(msg))
	}
	return nil
}

// TextsHandle is the address texts go to, written as Messages has it, and whether it's one of
// the person's own (then the texts are a note-to-self thread on every device of theirs).
func TextsHandle(ctx context.Context, to string) (addr string, own bool, err error) {
	to = strings.TrimSpace(to)
	switch {
	case strings.Contains(to, "@"):
		addr = strings.ToLower(to)
	case looksLikePhone(to):
		d := digits(to)
		switch {
		case strings.HasPrefix(to, "+"):
			addr = "+" + d
		case len(d) == 10:
			addr = "+1" + d // a US number written without its country code
		default:
			addr = "+" + d
		}
	default:
		return "", false, fmt.Errorf("%q isn't a phone number or an email address", to)
	}
	if runtime.GOOS != "darwin" {
		return addr, false, nil
	}
	same := func(a, b string) bool {
		if looksLikePhone(a) && looksLikePhone(b) {
			return phoneKey(a) == phoneKey(b)
		}
		return strings.EqualFold(a, b)
	}
	if known, err := knownHandles(ctx); err == nil {
		for _, h := range known { // the form Messages has for it
			if same(h.ID, addr) {
				addr = h.ID
				break
			}
		}
	}
	// The person's own addresses: the ones their messages went out from.
	var mine []struct {
		A string `json:"a"`
	}
	if query(ctx, chatDB(), `select distinct destination_caller_id a from message where is_from_me = 1 and coalesce(destination_caller_id,'') <> '';`, &mine) == nil {
		for _, m := range mine {
			if same(m.A, addr) {
				own = true
			}
		}
	}
	return addr, own, nil
}

// ---------- is the person at the Mac ----------

var (
	idleRe   = regexp.MustCompile(`"HIDIdleTime"\s*=\s*(\d+)`)
	lockedRe = regexp.MustCompile(`"(?:IOConsoleLocked|CGSSessionScreenIsLocked)"\s*=\s*Yes`)
)

// macAway: the screen is locked, or nothing has been typed or clicked for idle.
func macAway(ctx context.Context, idle time.Duration) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	root, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-n", "Root", "-d1").Output()
	if err != nil {
		return false, "", fmt.Errorf("ioreg: %v", err)
	}
	hid, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-c", "IOHIDSystem", "-r", "-d", "1", "-k", "HIDIdleTime").Output()
	if err != nil {
		return false, "", fmt.Errorf("ioreg: %v", err)
	}
	return awayFrom(string(root), string(hid), idle)
}

func awayFrom(root, hid string, idle time.Duration) (bool, string, error) {
	if lockedRe.MatchString(root) {
		return true, "the screen is locked", nil
	}
	m := idleRe.FindStringSubmatch(hid)
	if m == nil {
		return false, "", errors.New("ioreg doesn't say how long the Mac has been idle")
	}
	ns, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return false, "", err
	}
	if d := time.Duration(ns); d >= idle {
		return true, "the Mac untouched for " + d.Round(time.Second).String(), nil
	}
	return false, "", nil
}
