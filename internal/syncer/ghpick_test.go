package syncer

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeGH stands in for GitHub's gh: tokens are "tok-<login>", and the API knows that alice
// (active) is in AliceOrg and sharedorg, bob is in sharedorg and bobcorp and can see
// stranger/collab, and dead's login no longer works. Anything else prints how it ran.
const fakeGH = `#!/bin/sh
echo "$*" >> "$FAKE_LOG"
case "$1 $2" in
"auth token")
	u=; while [ $# -gt 0 ]; do [ "$1" = -u ] && u=$2; shift; done
	case $u in alice|bob|dead) echo "tok-$u" ;; *) exit 1 ;; esac
	exit 0 ;;
"auth git-credential")
	in=$(cat | tr '\n' ' ')
	echo "real-credential token=${GH_TOKEN:-} $in"
	exit 0 ;;
esac
if [ "$1" = api ]; then
	case "${GH_TOKEN:-}|$*" in
	"tok-alice|api user --jq .login") echo alice ;;
	"tok-bob|api user --jq .login") echo Bob ;;
	"tok-alice|api --paginate user/orgs"*) printf 'AliceOrg\nsharedorg\n' ;;
	"tok-bob|api --paginate user/orgs"*) printf 'sharedorg\nbobcorp\n' ;;
	"tok-bob|api repos/stranger/collab --silent") ;;
	*"|api repos/"*"--silent"|"tok-dead|"*) exit 1 ;;
	*) echo "ran token=${GH_TOKEN:-} $*" ;;
	esac
	exit $?
fi
echo "ran token=${GH_TOKEN:-} $*"
`

func TestGHPicker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a shell script")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(home, ".local", "bin")
	realDir := filepath.Join(root, "real")
	for _, d := range []string{bin, realDir, filepath.Join(home, ".config", "gh")} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(filepath.Join(bin, "gh"), []byte(GHPicker), 0o755)
	os.WriteFile(filepath.Join(realDir, "gh"), []byte(fakeGH), 0o755)
	os.WriteFile(filepath.Join(home, ".config", "gh", "hosts.yml"), []byte(`github.com:
    users:
        bob:
            oauth_token: x
        alice:
            oauth_token: x
        dead:
            oauth_token: x
    git_protocol: https
    user: alice
    oauth_token: x
`), 0o600)
	log := filepath.Join(root, "calls.log")
	env := []string{
		"HOME=" + home, "PATH=" + bin + ":" + realDir + ":" + os.Getenv("PATH"), "FAKE_LOG=" + log,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
	}
	gh := func(dir, stdin string, extra []string, args ...string) string {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, "gh"), args...)
		cmd.Dir, cmd.Env, cmd.Stdin = dir, append(append([]string{}, env...), extra...), strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gh %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	repo := func(name string, remotes ...string) string {
		dir := filepath.Join(root, name)
		os.MkdirAll(dir, 0o755)
		git := func(a ...string) {
			c := exec.Command("git", a...)
			c.Dir, c.Env = dir, env
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", a, err, out)
			}
		}
		git("init", "-q")
		for i := 0; i < len(remotes); i += 2 {
			git("remote", "add", remotes[i], remotes[i+1])
		}
		return dir
	}
	bobRepo := repo("bobs", "origin", "https://github.com/bobcorp/r.git")
	fork := repo("fork", "origin", "git@github.com:bobcorp/r.git", "upstream", "https://github.com/AliceOrg/r")
	plain := repo("plain")

	for _, c := range []struct {
		dir  string
		args []string
		want string // the token gh ran with ("" = the active account, as gh would)
	}{
		{plain, []string{"pr", "list", "-R", "bobcorp/x"}, "tok-bob"},
		{plain, []string{"pr", "list", "--repo=AliceOrg/x"}, ""},
		{plain, []string{"pr", "list", "-Rgithub.com/BobCorp/x"}, "tok-bob"},
		{plain, []string{"api", "repos/bobcorp/x/pulls"}, "tok-bob"},
		{plain, []string{"api", "/orgs/bobcorp/repos"}, "tok-bob"},
		{plain, []string{"repo", "view", "https://github.com/bob/thing"}, "tok-bob"},
		{plain, []string{"repo", "clone", "bobcorp/r"}, "tok-bob"},
		{plain, []string{"pr", "list", "-R", "sharedorg/x"}, ""},
		{plain, []string{"pr", "list", "-R", "stranger/collab"}, "tok-bob"},
		{plain, []string{"pr", "list", "-R", "stranger/collab"}, "tok-bob"},
		{plain, []string{"pr", "list", "-R", "dead/x"}, ""},
		{plain, []string{"browse", "src/main.go"}, ""},
		{bobRepo, []string{"pr", "list"}, "tok-bob"},
		{bobRepo, []string{"api", "repos/{owner}/{repo}/pulls"}, "tok-bob"},
		{bobRepo, []string{"gist", "list"}, ""},
		{fork, []string{"pr", "create"}, ""}, // gh's repo there is upstream (AliceOrg)
	} {
		got := gh(c.dir, "", nil, c.args...)
		want := "ran token=" + c.want + " " + strings.Join(c.args, " ")
		if got != want {
			t.Errorf("gh %v in %s:\n got %q\nwant %q", c.args, filepath.Base(c.dir), got, want)
		}
	}
	calls, _ := os.ReadFile(log)
	if n := strings.Count(string(calls), "repos/stranger/collab --silent"); n != 2 { // alice, then bob; once
		t.Errorf("stranger/collab looked up %d times, want 2:\n%s", n, calls)
	}
	cache, _ := os.ReadFile(filepath.Join(home, ".cache", "sky", "gh-accounts"))
	if s := string(cache); !strings.HasPrefix(s, "active alice\n") || !strings.Contains(s, "owner sharedorg alice\n") || !strings.Contains(s, "owner bob bob\n") || strings.Contains(s, " dead\n") || strings.Contains(s, "tok-") {
		t.Errorf("cache:\n%s", s)
	}

	// Left alone: a token set by hand, gh's own commands, the off switch.
	if got := gh(bobRepo, "", []string{"GH_TOKEN=mine"}, "pr", "list"); got != "ran token=mine pr list" {
		t.Errorf("own GH_TOKEN: %q", got)
	}
	if got := gh(bobRepo, "", nil, "auth", "status"); got != "ran token= auth status" {
		t.Errorf("auth: %q", got)
	}
	if got := gh(bobRepo, "", []string{"SKY_GH_PLAIN=1"}, "pr", "list"); got != "ran token= pr list" {
		t.Errorf("off: %q", got)
	}

	// git's credential helper.
	cred := func(dir, in string, extra ...string) string {
		return gh(dir, in, extra, "auth", "git-credential", "get")
	}
	bobAnswer := "protocol=https\nhost=github.com\nusername=bob\npassword=tok-bob"
	if got := cred(plain, "protocol=https\nhost=github.com\nusername=bob\n"); got != bobAnswer {
		t.Errorf("named account: %q", got)
	}
	if got := cred(bobRepo, "protocol=https\nhost=github.com\n"); got != bobAnswer {
		t.Errorf("from the folder's remote: %q", got)
	}
	if got := cred(fork, "protocol=https\nhost=github.com\n"); got != bobAnswer { // git: origin first
		t.Errorf("fork's origin: %q", got)
	}
	if got := cred(plain, "protocol=https\nhost=github.com\n", "GIT_DIR="+filepath.Join(bobRepo, ".git")); got != bobAnswer {
		t.Errorf("while cloning (GIT_DIR): %q", got)
	}
	if got := cred(plain, "protocol=https\nhost=github.com\npath=bobcorp/r.git\n"); got != bobAnswer {
		t.Errorf("with the path: %q", got)
	}
	for _, in := range []string{
		"protocol=https\nhost=github.com\n",                          // no repo: the active account
		"protocol=https\nhost=github.com\nusername=x-access-token\n", // not an account here
		"protocol=https\nhost=github.com\nusername=alice\n",          // the active one
		"protocol=https\nhost=example.com\n",
	} {
		if got := cred(plain, in); !strings.HasPrefix(got, "real-credential token= ") || !strings.Contains(got, "host=") {
			t.Errorf("%q should go to gh as it is: %q", in, got)
		}
	}
	if got := gh(bobRepo, "protocol=https\nhost=github.com\n", nil, "auth", "git-credential", "store"); !strings.HasPrefix(got, "real-credential") {
		t.Errorf("store: %q", got)
	}

	// Without GitHub's gh further along PATH it says so instead of calling itself.
	cmd := exec.Command(filepath.Join(bin, "gh"), "pr", "list")
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin}
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "isn't installed") {
		t.Errorf("no real gh: %v %s", err, out)
	}
}
