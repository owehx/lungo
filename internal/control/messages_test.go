package control

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestBodyText(t *testing.T) {
	// The start of an attributed string as Messages keeps it, short and long (0x81: two bytes).
	short := append([]byte("\x04\x0bstreamtyped\x81\xe8\x03\x84\x01@\x84\x84\x84\x12NSAttributedString\x00\x84\x84\x08NSObject\x00\x85\x92\x84\x84\x84\x08NSString\x01\x94\x84\x01+\x05"), []byte("hello\x86\x84\x02iI")...)
	if got := bodyText(hex.EncodeToString(short)); got != "hello" {
		t.Fatalf("short: %q", got)
	}
	long := strings.Repeat("x", 300)
	lb := append([]byte("NSString\x01\x94\x84\x01+\x81\x2c\x01"), []byte(long+"\x86")...)
	if got := bodyText(hex.EncodeToString(lb)); got != long {
		t.Fatalf("long: %d bytes", len(got))
	}
	if bodyText("") != "" || bodyText("zz") != "" || bodyText(hex.EncodeToString([]byte("nothing here"))) != "" {
		t.Fatal("junk should be empty")
	}
}

func TestPeople(t *testing.T) {
	if phoneKey("+1 (555) 123-4567") != phoneKey("5551234567") || !looksLikePhone("(555) 123-4567") || looksLikePhone("Ada 2") {
		t.Fatal("phones")
	}
	list := []person{
		{Name: "Ada Lovelace", Phones: []string{"(555) 123-4567"}},
		{Name: "Ada Byron", Emails: []string{"ada@example.com"}},
		{Name: "Charles Babbage", Org: "Engines"},
	}
	names := func(ps []person) string {
		var s []string
		for _, p := range ps {
			s = append(s, p.Name)
		}
		return strings.Join(s, ",")
	}
	for q, want := range map[string]string{
		"ada":             "Ada Byron,Ada Lovelace",
		"ada love":        "Ada Lovelace",
		"+15551234567":    "Ada Lovelace",
		"4567":            "",
		"ada@example.com": "Ada Byron",
		"engines":         "Charles Babbage",
		"ada lovelace":    "Ada Lovelace",
	} {
		if got := names(findPeople(list, q)); got != want {
			t.Errorf("%q: %q, want %q", q, got, want)
		}
	}
}
