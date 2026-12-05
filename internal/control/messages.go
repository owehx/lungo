package control

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"skybuild/internal/paths"
)

// Messages and Contacts on the Mac: read from their own databases (read-only; Lungo's Full
// Disk Access), and sent through the Messages app (Lungo's permission to control it). They
// run on the Mac whichever device asks: that's where the person's messages are.

const sqlite = "/usr/bin/sqlite3"

func onMac() error {
	if runtime.GOOS != "darwin" {
		return errors.New("Messages and Contacts are on the person's Mac, and this isn't it")
	}
	return nil
}

// query runs SQL on a database, read-only, and decodes the rows.
func query(ctx context.Context, db, sql string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sqlite, "-readonly", "-json", db)
	cmd.Stdin = strings.NewReader(sql)
	var ob, eb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &ob, &eb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(eb.String())
		if strings.Contains(msg, "authorization denied") || strings.Contains(msg, "unable to open") {
			return fmt.Errorf("the Mac won't let this read %s: Lungo needs Full Disk Access (System Settings → Privacy & Security)", filepath.Base(db))
		}
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("reading %s: %s", filepath.Base(db), lastLine(msg))
	}
	if len(bytes.TrimSpace(ob.Bytes())) == 0 {
		return nil // no rows
	}
	return json.Unmarshal(ob.Bytes(), out)
}

func sqlString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// ---------- contacts ----------

type person struct {
	Name   string
	Org    string
	Phones []string // as written in Contacts
	Emails []string
}

var contactsCache struct {
	sync.Mutex
	at   time.Time
	list []person
}

// contacts are the person's contacts, every account's, with the same person once.
func contacts(ctx context.Context) ([]person, error) {
	contactsCache.Lock()
	defer contactsCache.Unlock()
	if time.Since(contactsCache.at) < 5*time.Minute {
		return contactsCache.list, nil
	}
	root := filepath.Join(paths.Home(), "Library", "Application Support", "AddressBook")
	dbs, _ := filepath.Glob(filepath.Join(root, "Sources", "*", "AddressBook-v22.abcddb"))
	dbs = append([]string{filepath.Join(root, "AddressBook-v22.abcddb")}, dbs...)
	seen := map[string]int{}
	var out []person
	var firstErr error
	for _, db := range dbs {
		if _, err := os.Stat(db); err != nil {
			continue
		}
		var rows []struct {
			First, Last, Nick, Org, Phones, Emails string
		}
		err := query(ctx, db, `select coalesce(r.ZFIRSTNAME,'') First, coalesce(r.ZLASTNAME,'') Last, coalesce(r.ZNICKNAME,'') Nick, coalesce(r.ZORGANIZATION,'') Org,
  coalesce((select group_concat(p.ZFULLNUMBER, char(31)) from ZABCDPHONENUMBER p where p.ZOWNER = r.Z_PK and p.ZFULLNUMBER is not null), '') Phones,
  coalesce((select group_concat(e.ZADDRESS, char(31)) from ZABCDEMAILADDRESS e where e.ZOWNER = r.Z_PK and e.ZADDRESS is not null), '') Emails
from ZABCDRECORD r where r.ZFIRSTNAME is not null or r.ZLASTNAME is not null or r.ZORGANIZATION is not null or r.ZNICKNAME is not null;`, &rows)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, r := range rows {
			name := strings.TrimSpace(r.First + " " + r.Last)
			if name == "" {
				name = r.Nick
			}
			if name == "" {
				name = r.Org
			}
			p := person{Name: name, Org: r.Org}
			if r.Nick != "" && r.Nick != name {
				p.Name += " (" + r.Nick + ")"
			}
			for _, s := range strings.Split(r.Phones, "\x1f") {
				if s = strings.TrimSpace(s); s != "" {
					p.Phones = append(p.Phones, s)
				}
			}
			for _, s := range strings.Split(r.Emails, "\x1f") {
				if s = strings.TrimSpace(s); s != "" {
					p.Emails = append(p.Emails, strings.ToLower(s))
				}
			}
			key := strings.ToLower(p.Name)
			if i, ok := seen[key]; ok { // the same person from another account: one entry
				out[i].Phones = addNew(out[i].Phones, p.Phones, phoneKey)
				out[i].Emails = addNew(out[i].Emails, p.Emails, strings.ToLower)
				continue
			}
			p.Phones = addNew(nil, p.Phones, phoneKey)
			seen[key] = len(out)
			out = append(out, p)
		}
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	contactsCache.at, contactsCache.list = time.Now(), out
	return out, nil
}

func addNew(have, more []string, key func(string) string) []string {
	for _, m := range more {
		dup := false
		for _, h := range have {
			if key(h) == key(m) {
				dup = true
				break
			}
		}
		if !dup {
			have = append(have, m)
		}
	}
	return have
}

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// phoneKey is what two ways of writing a number share: its last 10 digits.
func phoneKey(s string) string {
	d := digits(s)
	if len(d) > 10 {
		d = d[len(d)-10:]
	}
	return d
}

func looksLikePhone(s string) bool {
	if len(digits(s)) < 7 {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) && !strings.ContainsRune("+-() .", r) {
			return false
		}
	}
	return true
}

// findPeople are the contacts a query names: by name (every word), number or email.
func findPeople(list []person, q string) []person {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return nil
	}
	var out []person
	for _, p := range list {
		ok := false
		switch {
		case looksLikePhone(q):
			for _, ph := range p.Phones {
				if phoneKey(ph) == phoneKey(q) || strings.HasSuffix(digits(ph), digits(q)) {
					ok = true
				}
			}
		case strings.Contains(q, "@"):
			for _, e := range p.Emails {
				if e == q {
					ok = true
				}
			}
		default:
			hay := strings.ToLower(p.Name + " " + p.Org)
			ok = true
			for _, w := range strings.Fields(q) {
				if !strings.Contains(hay, w) {
					ok = false
					break
				}
			}
		}
		if ok {
			out = append(out, p)
		}
	}
	// Exact names first, then shorter ones (a closer match).
	sort.SliceStable(out, func(i, j int) bool {
		ei, ej := strings.EqualFold(out[i].Name, q), strings.EqualFold(out[j].Name, q)
		if ei != ej {
			return ei
		}
		return len(out[i].Name) < len(out[j].Name)
	})
	return out
}

func (p person) String() string {
	s := p.Name
	if p.Org != "" && !strings.Contains(p.Name, p.Org) {
		s += " · " + p.Org
	}
	if len(p.Phones) > 0 {
		s += " · " + strings.Join(p.Phones, ", ")
	}
	if len(p.Emails) > 0 {
		s += " · " + strings.Join(p.Emails, ", ")
	}
	return s
}

func (c *Control) contacts(ctx context.Context, a args) (string, error) {
	if err := onMac(); err != nil {
		return "", err
	}
	q := strings.TrimSpace(a.Query)
	if q == "" {
		return "", errors.New("say who to look for (query): a name, a number or an email")
	}
	list, err := contacts(ctx)
	if err != nil {
		return "", err
	}
	found := findPeople(list, q)
	if len(found) == 0 {
		return fmt.Sprintf("No one in the person's contacts matches %q.", q), nil
	}
	var b strings.Builder
	for i, p := range found {
		if i == 25 {
			fmt.Fprintf(&b, "… and %d more: narrow it down.\n", len(found)-25)
			break
		}
		b.WriteString("- " + p.String() + "\n")
	}
	return b.String(), nil
}

// ---------- messages ----------

func chatDB() string { return filepath.Join(paths.Home(), "Library", "Messages", "chat.db") }

// appleTime is a time as Messages keeps it: since 2001, in nanoseconds (seconds long ago).
func appleTime(v int64) time.Time {
	base := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if v > 1e12 {
		return base.Add(time.Duration(v)).Local()
	}
	return base.Add(time.Duration(v) * time.Second).Local()
}

func toAppleTime(t time.Time) int64 {
	return t.Sub(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)).Nanoseconds()
}

// bodyText is a message's text where Messages keeps it only as an attributed string.
func bodyText(hexBody string) string {
	b, err := hex.DecodeString(hexBody)
	if err != nil || len(b) == 0 {
		return ""
	}
	i := bytes.Index(b, []byte("NSString"))
	if i < 0 {
		return ""
	}
	b = b[i+len("NSString"):]
	j := bytes.IndexByte(b[:min(len(b), 12)], '+')
	if j < 0 || j+1 >= len(b) {
		return ""
	}
	b = b[j+1:]
	n := int(b[0])
	b = b[1:]
	switch n {
	case 0x81:
		if len(b) < 2 {
			return ""
		}
		n, b = int(binary.LittleEndian.Uint16(b)), b[2:]
	case 0x82:
		if len(b) < 4 {
			return ""
		}
		n, b = int(binary.LittleEndian.Uint32(b)), b[4:]
	}
	if n > len(b) {
		n = len(b)
	}
	return string(b[:n])
}

type msgRow struct {
	ID       int64  `json:"id"`
	Date     int64  `json:"date"`
	Me       int    `json:"me"`
	Text     string `json:"text"`
	Body     string `json:"body"`
	Handle   string `json:"handle"`
	Read     int    `json:"read"`
	Error    int    `json:"error"`
	Deliv    int    `json:"deliv"`
	Attach   int    `json:"attach"`
	Chat     int64  `json:"chat"`
	ChatName string `json:"chat_name"`
	Ident    string `json:"ident"`
	Style    int    `json:"style"`
	Service  string `json:"service"`
}

func (m msgRow) text() string {
	t := m.Text
	if strings.TrimSpace(t) == "" {
		t = bodyText(m.Body)
	}
	t = strings.ReplaceAll(t, "￼", "") // where an attachment sits in the text
	t = strings.TrimSpace(t)
	if m.Attach > 0 {
		if t != "" {
			t += " "
		}
		t += fmt.Sprintf("[%d attachment%s]", m.Attach, map[bool]string{true: "s"}[m.Attach > 1])
	}
	if t == "" {
		t = "(no text: a reaction, a sticker or an effect)"
	}
	return t
}

// names are contact names for handles (numbers and emails), as far as Contacts knows them.
func names(ctx context.Context) func(handle string) string {
	list, _ := contacts(ctx)
	byKey := map[string]string{}
	for _, p := range list {
		for _, ph := range p.Phones {
			if k := phoneKey(ph); len(k) >= 7 {
				byKey[k] = p.Name
			}
		}
		for _, e := range p.Emails {
			byKey[e] = p.Name
		}
	}
	return func(h string) string {
		if n := byKey[strings.ToLower(h)]; n != "" {
			return n
		}
		if looksLikePhone(h) {
			if n := byKey[phoneKey(h)]; n != "" {
				return n
			}
		}
		return h
	}
}

const msgCols = `m.ROWID id, m.date date, m.is_from_me me, coalesce(m.text,'') text, case when m.text is null or m.text = '' or m.text = char(65532) then coalesce(hex(m.attributedBody),'') else '' end body,
  coalesce(h.id,'') handle, m.is_read read, m.error error, m.is_delivered deliv, m.cache_has_attachments attach, coalesce(m.service,'') service`

func (c *Control) messagesRead(ctx context.Context, a args) (string, error) {
	if err := onMac(); err != nil {
		return "", err
	}
	limit := a.Limit
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 200)
	name := names(ctx)
	with := strings.TrimSpace(a.With)
	if with == "" {
		// The latest conversations, each with its last message.
		var rows []msgRow
		err := query(ctx, chatDB(), `select `+msgCols+`, c.ROWID chat, coalesce(c.display_name,'') chat_name, coalesce(c.chat_identifier,'') ident, coalesce(c.style,0) style
from chat c
join chat_message_join j on j.chat_id = c.ROWID and j.message_date = (select max(message_date) from chat_message_join where chat_id = c.ROWID)
join message m on m.ROWID = j.message_id
left join handle h on h.ROWID = m.handle_id
order by j.message_date desc limit `+fmt.Sprint(limit)+`;`, &rows)
		if err != nil {
			return "", err
		}
		if len(rows) == 0 {
			return "No conversations in Messages on the Mac.", nil
		}
		var b strings.Builder
		b.WriteString("Latest conversations in Messages (newest first):\n")
		for _, m := range rows {
			who := m.ChatName
			if who == "" {
				who = name(m.Ident)
			}
			if m.Style == 43 && m.ChatName == "" {
				who = "a group (" + m.Ident + ")"
			}
			from := "them"
			if m.Me == 1 {
				from = "me"
			} else if m.Style == 43 {
				from = name(m.Handle)
			}
			unread := ""
			if m.Me == 0 && m.Read == 0 {
				unread = " · unread"
			}
			fmt.Fprintf(&b, "- %s · %s%s\n    %s: %s\n", who, when(appleTime(m.Date)), unread, from, clipLine(m.text(), 300))
		}
		return b.String(), nil
	}

	// One conversation: the person (by name, number or email) or a group by its name.
	handles, label, err := handlesFor(ctx, with)
	if err != nil {
		return "", err
	}
	conds := []string{}
	if len(handles) > 0 {
		var hs []string
		for _, h := range handles {
			hs = append(hs, sqlString(h))
		}
		conds = append(conds, `c.ROWID in (select chj.chat_id from chat_handle_join chj join handle hh on hh.ROWID = chj.handle_id join chat cc on cc.ROWID = chj.chat_id where cc.style = 45 and hh.id in (`+strings.Join(hs, ",")+`))`)
	}
	conds = append(conds, `(c.display_name <> '' and lower(c.display_name) like `+sqlString("%"+strings.ToLower(with)+"%")+`)`)
	var rows []msgRow
	err = query(ctx, chatDB(), `select * from (select `+msgCols+`, c.ROWID chat, coalesce(c.display_name,'') chat_name, coalesce(c.chat_identifier,'') ident, coalesce(c.style,0) style
from message m
join chat_message_join j on j.message_id = m.ROWID
join chat c on c.ROWID = j.chat_id
left join handle h on h.ROWID = m.handle_id
where (`+strings.Join(conds, " or ")+`) and m.item_type = 0
order by m.date desc limit `+fmt.Sprint(limit)+`) order by date asc;`, &rows)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return fmt.Sprintf("No messages with %s on the Mac.", label), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Messages with %s (oldest first, the last %d):\n", label, len(rows))
	for _, m := range rows {
		from := name(m.Handle)
		if m.Me == 1 {
			from = "me"
		}
		state := ""
		switch {
		case m.Me == 1 && m.Error != 0:
			state = " (didn't go through)"
		case m.Me == 0 && m.Read == 0:
			state = " (unread)"
		}
		where := ""
		if m.Style == 43 {
			where = " in " + firstNonEmpty(m.ChatName, "a group")
		}
		fmt.Fprintf(&b, "[%s%s] %s%s: %s\n", appleTime(m.Date).Format("Jan 2 15:04"), where, from, state, m.text())
	}
	return b.String(), nil
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func clipLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func when(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return t.Format("Jan 2 15:04")
}

// handlesFor are the Messages addresses a name, number or email stands for.
func handlesFor(ctx context.Context, with string) ([]string, string, error) {
	if strings.Contains(with, "@") {
		return []string{strings.ToLower(with)}, with, nil
	}
	known, err := knownHandles(ctx)
	if err != nil {
		return nil, "", err
	}
	match := func(phones []string, emails []string) []string {
		var out []string
		for _, h := range known {
			if looksLikePhone(h.ID) {
				for _, p := range phones {
					if phoneKey(p) == phoneKey(h.ID) {
						out = append(out, h.ID)
					}
				}
			} else {
				for _, e := range emails {
					if strings.EqualFold(e, h.ID) {
						out = append(out, h.ID)
					}
				}
			}
		}
		return out
	}
	if looksLikePhone(with) {
		return match([]string{with}, nil), with, nil
	}
	list, err := contacts(ctx)
	if err != nil {
		return nil, "", err
	}
	people := findPeople(list, with)
	if len(people) == 0 {
		return nil, with, nil // perhaps a group's name
	}
	if len(people) > 1 && !strings.EqualFold(people[0].Name, with) {
		var b strings.Builder
		for i, p := range people {
			if i == 10 {
				break
			}
			b.WriteString("\n- " + p.String())
		}
		return nil, "", fmt.Errorf("%q could be any of these; say which (a full name or the number):%s", with, b.String())
	}
	p := people[0]
	return match(p.Phones, p.Emails), p.Name, nil
}

type handleRow struct {
	ID      string `json:"id"`
	Service string `json:"service"`
	Last    int64  `json:"last"`
}

// knownHandles are the addresses Messages has talked with, the latest first.
func knownHandles(ctx context.Context) ([]handleRow, error) {
	var rows []handleRow
	err := query(ctx, chatDB(), `select h.id id, h.service service, coalesce((select max(m.date) from message m where m.handle_id = h.ROWID), 0) last from handle h order by last desc;`, &rows)
	return rows, err
}

// sendScript sends a message through the Messages app: iMessage, or SMS (through the
// person's iPhone) for a number that isn't on iMessage.
const sendScript = `on run argv
	set addr to item 1 of argv
	set msg to item 2 of argv
	set svcName to item 3 of argv
	tell application "Messages"
		if svcName is "SMS" then
			set svc to 1st account whose service type = SMS
		else
			set svc to 1st account whose service type = iMessage
		end if
		send msg to participant addr of svc
	end tell
end run`

func (c *Control) messagesSend(ctx context.Context, who Caller, a args) (string, error) {
	if err := onMac(); err != nil {
		return "", err
	}
	text := a.Text
	to := strings.TrimSpace(a.Recipient)
	if strings.TrimSpace(text) == "" {
		return "", errors.New("say what to send (text)")
	}
	if to == "" {
		return "", errors.New("say who to send it to (to): a name from the person's contacts, a number or an email")
	}
	addr, label, service, err := resolveRecipient(ctx, to)
	if err != nil {
		return "", err
	}
	if s := strings.ToLower(strings.TrimSpace(a.Service)); s == "sms" {
		service = "SMS"
	} else if s == "imessage" {
		service = "iMessage"
	}
	start := time.Now().Add(-2 * time.Second)
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(sctx, "/usr/bin/osascript", "-", addr, text, service)
	cmd.Stdin = strings.NewReader(sendScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "-1743") || strings.Contains(msg, "Not authorized") {
			return "", errors.New("the Mac won't let this control Messages: allow it in System Settings → Privacy & Security → Automation (Lungo → Messages)")
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("Messages couldn't send it: %s", lastLine(msg))
	}
	// Did it go? Messages records it at once, and says when it's delivered or failed.
	state := "sent"
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var rows []msgRow
		query(ctx, chatDB(), `select `+msgCols+` from message m left join handle h on h.ROWID = m.handle_id
where m.is_from_me = 1 and m.date >= `+fmt.Sprint(toAppleTime(start))+` and lower(h.id) = lower(`+sqlString(addr)+`) order by m.date desc limit 1;`, &rows)
		if len(rows) > 0 {
			m := rows[0]
			if m.Error != 0 {
				hint := ""
				if service == "iMessage" && looksLikePhone(addr) {
					hint = " (if the number isn't on iMessage, send again with service: sms)"
				}
				return "", fmt.Errorf("Messages couldn't deliver it to %s (error %d)%s", label, m.Error, hint)
			}
			if m.Deliv == 1 {
				state = "delivered"
				break
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(700 * time.Millisecond):
		}
	}
	if state == "delivered" {
		return fmt.Sprintf("Sent to %s (%s, by %s) and delivered.", label, addr, service), nil
	}
	return fmt.Sprintf("Sent to %s (%s, by %s); not shown as delivered yet (messages_read with them shows it later).", label, addr, service), nil
}

// resolveRecipient is where a message to "to" goes: the address, who it is, and how
// (iMessage unless the only talk with that number has been by SMS).
func resolveRecipient(ctx context.Context, to string) (addr, label, service string, err error) {
	known, _ := knownHandles(ctx)
	serviceOf := func(a string) string {
		for _, h := range known { // the latest first
			if (looksLikePhone(a) && looksLikePhone(h.ID) && phoneKey(a) == phoneKey(h.ID)) || strings.EqualFold(a, h.ID) {
				if h.Service == "SMS" || h.Service == "RCS" {
					return "SMS"
				}
				return "iMessage"
			}
		}
		return "iMessage"
	}
	normal := func(a string) string {
		if !looksLikePhone(a) {
			return strings.ToLower(a)
		}
		// The form Messages has for it, if it has talked with it.
		for _, h := range known {
			if looksLikePhone(h.ID) && phoneKey(h.ID) == phoneKey(a) {
				return h.ID
			}
		}
		d := digits(a)
		if strings.HasPrefix(strings.TrimSpace(a), "+") {
			return "+" + d
		}
		if len(d) == 10 {
			return "+1" + d // a US number written without its country code
		}
		return d
	}
	if strings.Contains(to, "@") || looksLikePhone(to) {
		a := normal(to)
		label = to
		if list, err := contacts(ctx); err == nil {
			if p := findPeople(list, to); len(p) == 1 {
				label = p[0].Name
			}
		}
		return a, label, serviceOf(a), nil
	}
	list, err := contacts(ctx)
	if err != nil {
		return "", "", "", err
	}
	people := findPeople(list, to)
	if len(people) == 0 {
		return "", "", "", fmt.Errorf("no one in the person's contacts is called %q: ask them for the number, or use contacts to look", to)
	}
	if len(people) > 1 && !strings.EqualFold(people[0].Name, to) {
		var b strings.Builder
		for i, p := range people {
			if i == 10 {
				break
			}
			b.WriteString("\n- " + p.String())
		}
		return "", "", "", fmt.Errorf("%q could be any of these, so nothing was sent; send again to the right number:%s", to, b.String())
	}
	p := people[0]
	var options []string
	options = append(options, p.Phones...)
	options = append(options, p.Emails...)
	if len(options) == 0 {
		return "", "", "", fmt.Errorf("%s has no number or email in Contacts", p.Name)
	}
	// The address they've talked on most recently; else, with one, that one.
	for _, h := range known {
		for _, o := range options {
			if (looksLikePhone(o) && looksLikePhone(h.ID) && phoneKey(o) == phoneKey(h.ID)) || strings.EqualFold(o, h.ID) {
				return h.ID, p.Name, serviceOf(h.ID), nil
			}
		}
	}
	if len(options) == 1 {
		a := normal(options[0])
		return a, p.Name, serviceOf(a), nil
	}
	return "", "", "", fmt.Errorf("%s has more than one number or email and no messages yet on any, so nothing was sent; send again to one of: %s", p.Name, strings.Join(options, ", "))
}
