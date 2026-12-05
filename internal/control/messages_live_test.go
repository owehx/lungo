package control

import (
	"context"
	"os"
	"strings"
	"testing"
)

// SKY_LIVE_MESSAGES=1: against the Mac's own Messages and Contacts, read-only (nothing is
// sent), printing nothing personal.
func TestMessagesLive(t *testing.T) {
	if os.Getenv("SKY_LIVE_MESSAGES") == "" {
		t.Skip("SKY_LIVE_MESSAGES=1 to run")
	}
	ctx := context.Background()
	var rows []struct {
		Ident string `json:"ident"`
	}
	if err := query(ctx, chatDB(), `select c.chat_identifier ident from chat c join chat_message_join j on j.chat_id = c.ROWID where c.style = 45 and c.chat_identifier like '+%' order by j.message_date desc limit 1;`, &rows); err != nil || len(rows) == 0 {
		t.Fatalf("a recent conversation: %v", err)
	}
	num := rows[0].Ident
	list, err := contacts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d contacts", len(list))
	people := findPeople(list, num)
	if len(people) == 0 {
		t.Skip("the latest conversation isn't with a contact")
	}
	p := people[0]
	addr, label, service, err := resolveRecipient(ctx, p.Name)
	if err != nil {
		if strings.Contains(err.Error(), "could be any of these") {
			t.Logf("the name is shared by more than one contact: refused, as it should be")
			return
		}
		t.Fatal(err)
	}
	if phoneKey(addr) != phoneKey(num) || label != p.Name {
		t.Fatalf("by name it would go elsewhere: same number %v, same person %v", phoneKey(addr) == phoneKey(num), label == p.Name)
	}
	t.Logf("by name → the number of the latest conversation, by %s", service)
	c := New(nil, "test")
	out, err := c.messagesRead(ctx, args{With: p.Name, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "Messages with ") {
		t.Fatalf("the conversation: %d lines", len(lines))
	}
	t.Logf("the conversation: %d messages read", len(lines)-1)
}
