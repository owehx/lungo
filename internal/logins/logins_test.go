package logins

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseGHHosts(t *testing.T) {
	multi := `github.com:
    git_protocol: https
    users:
        teddyoweh:
        clintonimaroo:
            oauth_token: gho_x
        owehx:
    user: owehx
ghe.example.com:
    users:
        me:
    user: me
`
	got := parseGHHosts(multi)
	want := []ghHost{{Host: "github.com", Users: []string{"teddyoweh", "clintonimaroo", "owehx"}, Active: "owehx"}, {Host: "ghe.example.com", Users: []string{"me"}, Active: "me"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("multi:\n got %+v\nwant %+v", got, want)
	}
	old := "github.com:\n    oauth_token: gho_x\n    user: solo\n    git_protocol: ssh\n"
	if got := parseGHHosts(old); len(got) != 1 || !reflect.DeepEqual(got[0].Users, []string{"solo"}) || got[0].Active != "solo" {
		t.Fatalf("old format: %+v", got)
	}
}

func TestParseINIAndRemoveSection(t *testing.T) {
	text := "[default]\nregion = us-east-1\n\n[profile work]\nsso_session = corp\n# comment\n[teddy]\ntoken_id = \"ak-1\"\nactive = true\n"
	secs := parseINI(text)
	if len(secs) != 3 || secs[1].Name != "profile work" || secs[2].Keys["token_id"] != "ak-1" || secs[2].Keys["active"] != "true" {
		t.Fatalf("parse: %+v", secs)
	}
	out, ok := removeSection(text, "profile work")
	if !ok || strings.Contains(out, "sso_session") || !strings.Contains(out, "[teddy]") || !strings.Contains(out, "region = us-east-1") {
		t.Fatalf("remove: %v %q", ok, out)
	}
	if _, ok := removeSection(text, "nope"); ok {
		t.Fatal("removed a section that isn't there")
	}
}

func TestKubeName(t *testing.T) {
	if n, d := kubeName("gke_my-project_us-central1-a_my-cluster"); n != "my-cluster" || d != "GKE · my-project · us-central1-a" {
		t.Fatal(n, d)
	}
	if n, d := kubeName("arn:aws:eks:us-east-1:123456789012:cluster/prod"); n != "prod" || d != "EKS · 123456789012 · us-east-1" {
		t.Fatal(n, d)
	}
	if n, d := kubeName("minikube"); n != "minikube" || d != "" {
		t.Fatal(n, d)
	}
}

func TestShqPath(t *testing.T) {
	old := home
	home = "/Users/x"
	defer func() { home = old }()
	for in, want := range map[string]string{
		"/Users/x/.vercel-accounts/work":          "~/.vercel-accounts/work",
		"/Users/x/Library/Application Support/vc": `"$HOME/Library/Application Support/vc"`,
		"/opt/odd dir": "'/opt/odd dir'",
		"/Users/x/.skybuild/logins/vercel/teddy-1": "~/.skybuild/logins/vercel/teddy-1",
	} {
		if got := shqPath(in); got != want {
			t.Errorf("shqPath(%q) = %s, want %s", in, got, want)
		}
	}
}

// A fake Vercel login: auth.json and config.json the way the CLI writes them.
func fakeVercel(t *testing.T, dir, userID, username, team string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	auth := `{"token":"tok-` + userID + `","userId":"` + userID + `","cachedUser":{"id":"` + userID + `","username":"` + username + `"},"refreshToken":"r","expiresAt":1}`
	cfg := `{"currentTeam":"team_` + team + `","cachedTeamSlugs":{"team_` + team + `":{"slug":"` + team + `"}}}`
	for name, body := range map[string]string{"auth.json": auth, "config.json": cfg} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func tokenIn(t *testing.T, dir string) string {
	t.Helper()
	v, ok := readVercel(dir)
	if !ok {
		return ""
	}
	b, _ := os.ReadFile(filepath.Join(dir, "auth.json"))
	_ = v
	s := string(b)
	i := strings.Index(s, `"token":"`) + len(`"token":"`)
	return s[i : i+strings.Index(s[i:], `"`)]
}

func TestVercelSwitchKeepsEveryLogin(t *testing.T) {
	old := home
	home = t.TempDir()
	defer func() { home = old }()
	t.Setenv("SKYBUILD_HOME", filepath.Join(home, ".skybuild"))
	t.Setenv("XDG_DATA_HOME", "")

	fakeVercel(t, vercelDir(), "u-a", "alice", "alpha")
	fakeVercel(t, filepath.Join(home, ".vercel-accounts", "work"), "u-b", "bob", "beta")
	fakeVercel(t, filepath.Join(home, ".vercel-accounts", "backup-20261120"), "u-z", "zed", "zz") // backups aren't accounts

	vt := vercelTool()
	ctx := context.Background()
	accts, _ := vt.scan(ctx)
	if len(accts) != 2 || !accts[0].Active || accts[0].Name != "alice" || accts[0].Detail != "team alpha" || accts[1].Name != "bob" || accts[1].Saved == "" {
		t.Fatalf("scan: %+v", accts)
	}
	if !strings.Contains(accts[1].Use, "vercel -Q ~/.vercel-accounts/work") {
		t.Fatalf("use: %s", accts[1].Use)
	}

	// Switch to bob: alice is put aside in sky's store, bob becomes the CLI's login.
	if err := vt.use(ctx, accts[1]); err != nil {
		t.Fatal(err)
	}
	if tokenIn(t, vercelDir()) != "tok-u-b" {
		t.Fatal("bob isn't active")
	}
	aliceHome := filepath.Join(home, ".skybuild", "logins", "vercel", "alice")
	if tokenIn(t, aliceHome) != "tok-u-a" {
		t.Fatal("alice wasn't kept")
	}
	accts, _ = vt.scan(ctx)
	if len(accts) != 2 || accts[0].Name != "bob" || !accts[0].Active || accts[1].Name != "alice" {
		t.Fatalf("after switch: %+v", accts)
	}

	// The CLI refreshes bob's token while he is active; switching back writes it to his own
	// folder, so his saved copy is never the stale one.
	fakeVercel(t, vercelDir(), "u-b", "bob", "beta2")
	if err := vt.use(ctx, accts[1]); err != nil {
		t.Fatal(err)
	}
	if v, _ := readVercel(filepath.Join(home, ".vercel-accounts", "work")); v.Team != "beta2" {
		t.Fatalf("bob's folder has the old login: %+v", v)
	}
	if tokenIn(t, vercelDir()) != "tok-u-a" {
		t.Fatal("alice isn't active again")
	}

	// Adding an account: the current one is kept, and the CLI is left signed out for vercel login.
	if err := vt.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(vercelDir(), "auth.json")) {
		t.Fatal("vercel login would sign in alice again")
	}
	accts, _ = vt.scan(ctx)
	if len(accts) != 2 || accts[0].Active || accts[1].Active {
		t.Fatalf("after prepare: %+v", accts)
	}

	// Removing a saved login takes its folder away, and only folders in the stores.
	if err := vt.remove(ctx, Account{ID: "x", Saved: filepath.Join(home, "elsewhere")}); err == nil {
		t.Fatal("removed a folder outside the stores")
	}
}

func TestModalProfiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "modal.toml")
	t.Setenv("MODAL_CONFIG_PATH", path)
	t.Setenv("MODAL_PROFILE", "")
	t.Setenv("SKYBUILD_HOME", t.TempDir())
	os.WriteFile(path, []byte("[me]\ntoken_id = \"ak-1\"\ntoken_secret = \"as-1\"\n\n[team]\ntoken_id = \"ak-2\"\ntoken_secret = \"as-2\"\nactive = true\n"), 0o600)
	mt := modalTool()
	accts, _ := mt.scan(context.Background())
	if len(accts) != 2 || accts[0].Active || !accts[1].Active || accts[0].Use != "MODAL_PROFILE=me modal …" {
		t.Fatalf("%+v", accts)
	}
	if err := mt.remove(context.Background(), accts[0]); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "[me]") || !strings.Contains(string(b), "[team]") {
		t.Fatalf("after remove: %s", b)
	}
}

func TestContextHasNoSecretsAndSaysHow(t *testing.T) {
	tools := []Tool{
		{ID: "github", Label: "GitHub", CLI: "gh", Switch: "gh auth switch -u <login>", Accounts: []Account{
			{ID: "github.com/a", Name: "a", Active: true, Use: "gh …"},
			{ID: "github.com/b", Name: "b", Use: "GH_TOKEN=$(gh auth token -u b) gh …", Label: "Work", Note: "spawnlabs repos"},
			{ID: "github.com/c", Name: "c", State: "expired", Relogin: "gh auth login -h github.com", Use: "x"},
		}},
		{ID: "stripe", Label: "Stripe", CLI: "stripe"},
	}
	s := Context(tools, time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC))
	for _, want := range []string{"name: cli-logins", "Active: **a**", "`gh auth switch -u <login>`", "| Work (b) |", "note: spawnlabs repos", "**signed out**: `gh auth login -h github.com`", skillMark} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Contains(s, "## Stripe") {
		t.Error("a tool with no accounts is listed")
	}
	if !sameButTime(s, Context(tools, time.Now())) {
		t.Error("the time stamp alone makes the skill look changed")
	}
}

func TestWriteSkillLeavesSomeoneElsesAlone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	p := filepath.Join(dir, "skills", SkillName, "SKILL.md")
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte("my own skill"), 0o644)
	if err := WriteSkill("new " + skillMark); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "my own skill" {
		t.Fatal("overwrote a skill Lungo didn't write")
	}
	os.Remove(p)
	if err := WriteSkill("ours " + skillMark); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSkill(); err != nil || exists(filepath.Dir(p)) {
		t.Fatal("didn't remove its own skill", err)
	}
}
