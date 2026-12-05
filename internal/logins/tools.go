package logins

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"skybuild/internal/osx"
	"skybuild/internal/paths"
)

// registry is every tool, in the order the app shows them.
func registry() []*tool {
	return []*tool{
		githubTool(), gcloudTool(), awsTool(), vercelTool(), modalTool(), kubeTool(), azureTool(),
		flyTool(), cloudflareTool(), railwayTool(), supabaseTool(), firebaseTool(), huggingfaceTool(),
		stripeTool(), codexTool(), expoTool(), dockerTool(), npmTool(), kaggleTool(),
	}
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func xdgConfig() string { return envOr("XDG_CONFIG_HOME", filepath.Join(home, ".config")) }

func hasAny(names ...string) func() bool {
	return func() bool {
		for _, n := range names {
			if osx.Has(n) {
				return true
			}
		}
		return false
	}
}

// eachLimited runs fn for every account, n at a time, and collects what it says.
func eachLimited(accts []Account, n int, fn func(Account) (result, bool)) map[string]result {
	out := map[string]result{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, n)
	for _, a := range accts {
		wg.Add(1)
		sem <- struct{}{}
		go func(a Account) {
			defer wg.Done()
			defer func() { <-sem }()
			if r, ok := fn(a); ok {
				mu.Lock()
				out[a.ID] = r
				mu.Unlock()
			}
		}(a)
	}
	wg.Wait()
	return out
}

var signedOutWords = regexp.MustCompile(`(?i)expired|not logged in|no access token|unauthori[sz]ed|reauthenticat|invalid_grant|log ?in again|login again|not authenticated|token is not valid|invalid token|bad credentials`)

// failed turns a tool's error into a check result: signed out (in a few words; the row offers
// the sign-in), or some other problem in the tool's own words.
func failed(err error) result {
	msg := strings.TrimSpace(strings.NewReplacer("✘", "", "[ERROR]", "", "✖", "").Replace(err.Error()))
	if signedOutWords.MatchString(msg) {
		if strings.Contains(strings.ToLower(msg), "expired") {
			return result{State: "expired", Problem: "Session expired"}
		}
		return result{State: "expired", Problem: "Signed out"}
	}
	return result{State: "error", Problem: trimURL(msg)}
}

var urlInParens = regexp.MustCompile(`\s*\(https?://[^)]*\)`)

func trimURL(s string) string { return strings.TrimSpace(urlInParens.ReplaceAllString(s, "")) }

// ---------- GitHub ----------

func ghConfigDir() string {
	if d := os.Getenv("GH_CONFIG_DIR"); d != "" {
		return d
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "gh")
	}
	if runtime.GOOS == "windows" && os.Getenv("AppData") != "" {
		return filepath.Join(os.Getenv("AppData"), "GitHub CLI")
	}
	return filepath.Join(home, ".config", "gh")
}

func githubTool() *tool {
	hosts := filepath.Join(ghConfigDir(), "hosts.yml")
	return &tool{
		id: "github", label: "GitHub", icon: "github", cli: "gh",
		where: tilde(hosts) + ", tokens in the keychain", add: "gh auth login", get: "https://cli.github.com",
		switchHint: "gh auth switch -u <login>",
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(hosts)
			if err != nil {
				return nil, nil
			}
			var out []Account
			for _, h := range parseGHHosts(string(b)) {
				for _, u := range h.Users {
					a := Account{ID: h.Host + "/" + u, Name: u, Active: u == h.Active, Relogin: "gh auth login -h " + shq(h.Host)}
					switch {
					case a.Active:
						a.Use = "gh …"
					case h.Host == "github.com":
						a.Use = "GH_TOKEN=$(gh auth token -u " + shq(u) + ") gh …"
					default:
						a.Use = "GH_HOST=" + shq(h.Host) + " GH_ENTERPRISE_TOKEN=$(gh auth token -h " + shq(h.Host) + " -u " + shq(u) + ") gh …"
					}
					if h.Host != "github.com" {
						a.Detail = h.Host
					}
					out = append(out, a)
				}
			}
			return out, nil
		},
		check: func(ctx context.Context, _ []Account) map[string]result {
			raw, _ := run(ctx, "gh", "auth", "status", "--json", "hosts") // exits 1 when any account fails
			var v struct {
				Hosts map[string][]struct {
					Login  string `json:"login"`
					State  string `json:"state"`
					Error  string `json:"error"`
					Scopes string `json:"scopes"`
				} `json:"hosts"`
			}
			if json.Unmarshal([]byte(raw), &v) != nil {
				return nil
			}
			out := map[string]result{}
			for host, accts := range v.Hosts {
				for _, a := range accts {
					if a.State == "success" {
						out[host+"/"+a.Login] = result{State: "ok"}
					} else {
						out[host+"/"+a.Login] = ghProblem(a.Error)
					}
				}
			}
			return out
		},
		use: func(ctx context.Context, a Account) error {
			host, login, _ := strings.Cut(a.ID, "/")
			_, err := run(ctx, "gh", "auth", "switch", "-h", host, "-u", login)
			return err
		},
		remove: func(ctx context.Context, a Account) error {
			host, login, _ := strings.Cut(a.ID, "/")
			_, err := run(ctx, "gh", "auth", "logout", "-h", host, "-u", login)
			return err
		},
	}
}

func ghProblem(msg string) result {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "suspended"):
		return result{State: "error", Problem: "GitHub suspended this account"}
	case strings.Contains(low, "401") || strings.Contains(low, "bad credentials"):
		return result{State: "expired", Problem: "Signed out: the token no longer works"}
	case strings.Contains(low, "keyring") || strings.Contains(low, "no token"):
		return result{State: "expired", Problem: "Signed out: the token is gone from the keychain"}
	case msg == "":
		return result{State: "error", Problem: "GitHub didn't accept this account"}
	}
	return failed(fmt.Errorf("%s", msg))
}

// ---------- Google Cloud ----------

type gcConfig struct {
	Name       string `json:"name"`
	IsActive   bool   `json:"is_active"`
	Properties struct {
		Core struct {
			Account string `json:"account"`
			Project string `json:"project"`
		} `json:"core"`
	} `json:"properties"`
}

func gcloudConfigs(ctx context.Context) []gcConfig {
	raw, err := run(ctx, "gcloud", "config", "configurations", "list", "--format=json")
	var cs []gcConfig
	if err == nil {
		_ = json.Unmarshal([]byte(raw), &cs)
	}
	return cs
}

func gcloudTool() *tool {
	dir := envOr("CLOUDSDK_CONFIG", filepath.Join(home, ".config", "gcloud"))
	if runtime.GOOS == "windows" && os.Getenv("CLOUDSDK_CONFIG") == "" && os.Getenv("AppData") != "" {
		dir = filepath.Join(os.Getenv("AppData"), "gcloud")
	}
	return &tool{
		id: "gcloud", label: "Google Cloud", icon: "gcp", cli: "gcloud", cloud: true,
		where: tilde(dir), add: "gcloud auth login", get: "https://cloud.google.com/sdk/docs/install",
		switchHint: "gcloud config set account <email>",
		scan: func(ctx context.Context) ([]Account, error) {
			if !osx.Has("gcloud") {
				return nil, nil
			}
			var auth []struct{ Account, Status string }
			var cs []gcConfig
			var wg sync.WaitGroup
			var authErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				raw, err := run(ctx, "gcloud", "auth", "list", "--format=json")
				if authErr = err; err == nil {
					authErr = json.Unmarshal([]byte(raw), &auth)
				}
			}()
			go func() { defer wg.Done(); cs = gcloudConfigs(ctx) }()
			wg.Wait()
			if authErr != nil {
				return nil, authErr
			}
			var out []Account
			for _, x := range auth {
				a := Account{ID: x.Account, Name: x.Account, Active: x.Status == "ACTIVE"}
				var cfg *gcConfig
				for i := range cs {
					if a.Active && cs[i].IsActive || !a.Active && cfg == nil && cs[i].Properties.Core.Account == x.Account {
						cfg = &cs[i]
					}
				}
				project := ""
				if cfg != nil {
					project = cfg.Properties.Core.Project
					var d []string
					if project != "" {
						d = append(d, "project "+project)
					}
					if cfg.Name != "default" {
						d = append(d, "config "+cfg.Name)
					}
					a.Detail = strings.Join(d, " · ")
				}
				if strings.HasSuffix(x.Account, ".gserviceaccount.com") {
					a.Kind = "service account"
				} else {
					a.Relogin = "gcloud auth login " + shq(x.Account)
				}
				if a.Active {
					a.Use = "gcloud …"
				} else {
					a.Use = "gcloud --account=" + shq(x.Account)
					if project != "" {
						a.Use += " --project=" + shq(project)
					}
					a.Use += " …"
				}
				out = append(out, a)
			}
			return out, nil
		},
		check: func(ctx context.Context, accts []Account) map[string]result {
			// One at a time: gcloud keeps its credentials in one SQLite file.
			return eachLimited(accts, 1, func(a Account) (result, bool) {
				_, err := run(ctx, "gcloud", "auth", "print-access-token", "--account="+a.ID, "--quiet")
				if ctx.Err() != nil {
					return result{}, false
				}
				if err != nil {
					return failed(err), true
				}
				return result{State: "ok"}, true
			})
		},
		use: func(ctx context.Context, a Account) error {
			for _, c := range gcloudConfigs(ctx) {
				if !c.IsActive && c.Properties.Core.Account == a.ID {
					_, err := run(ctx, "gcloud", "config", "configurations", "activate", c.Name)
					return err
				}
			}
			_, err := run(ctx, "gcloud", "config", "set", "account", a.ID)
			return err
		},
		remove: func(ctx context.Context, a Account) error {
			_, err := run(ctx, "gcloud", "auth", "revoke", a.ID, "--quiet")
			return err
		},
	}
}

// ---------- AWS ----------

func awsTool() *tool {
	cfgPath := envOr("AWS_CONFIG_FILE", filepath.Join(home, ".aws", "config"))
	credPath := envOr("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(home, ".aws", "credentials"))
	return &tool{
		id: "aws", label: "AWS", icon: "aws", cli: "aws", cloud: true,
		where: tilde(cfgPath) + " and " + tilde(credPath), add: "aws login --profile {name}", addName: "profile",
		get:        "https://aws.amazon.com/cli/",
		switchHint: "There is no global switch: put `AWS_PROFILE=<profile>` in front of each command.",
		scan: func(context.Context) ([]Account, error) {
			type prof struct {
				name string
				keys map[string]string
			}
			var order []string
			profs := map[string]*prof{}
			add := func(name string, keys map[string]string) {
				p := profs[name]
				if p == nil {
					p = &prof{name: name, keys: map[string]string{}}
					profs[name] = p
					order = append(order, name)
				}
				for k, v := range keys {
					p.keys[k] = v
				}
			}
			if b, err := os.ReadFile(cfgPath); err == nil {
				for _, s := range parseINI(string(b)) {
					switch {
					case s.Name == "default":
						add("default", s.Keys)
					case strings.HasPrefix(s.Name, "profile "):
						add(strings.TrimSpace(strings.TrimPrefix(s.Name, "profile ")), s.Keys)
					}
				}
			}
			if b, err := os.ReadFile(credPath); err == nil {
				for _, s := range parseINI(string(b)) {
					add(s.Name, s.Keys)
				}
			}
			active := envOr("AWS_PROFILE", envOr("AWS_DEFAULT_PROFILE", "default"))
			var out []Account
			for _, name := range order {
				k := profs[name].keys
				a := Account{ID: name, Name: name, Active: name == active}
				var d []string
				switch {
				case k["sso_session"] != "" || k["sso_start_url"] != "":
					a.Kind, a.Relogin = "SSO", "aws sso login --profile "+shq(name)
					if k["sso_account_id"] != "" {
						d = append(d, "account "+k["sso_account_id"])
					}
					if k["sso_role_name"] != "" {
						d = append(d, k["sso_role_name"])
					}
				case k["login_session"] != "":
					a.Kind, a.Relogin = "console login", "aws login --profile "+shq(name)
				case k["role_arn"] != "":
					a.Kind = "role"
					role := k["role_arn"]
					if i := strings.LastIndex(role, "/"); i >= 0 {
						role = role[i+1:]
					}
					d = append(d, role+" via "+k["source_profile"])
				case k["credential_process"] != "":
					a.Kind = "process"
				case k["aws_access_key_id"] != "":
					a.Kind, a.Relogin = "access key", "aws configure --profile "+shq(name)
				default:
					continue // settings only (a region), no way to sign in
				}
				if r := k["region"]; r != "" {
					d = append(d, r)
				}
				a.Detail = strings.Join(d, " · ")
				a.meta = k["region"]
				if a.Active {
					a.Use = "aws …"
				} else {
					a.Use = "AWS_PROFILE=" + shq(name) + " aws …"
				}
				out = append(out, a)
			}
			return out, nil
		},
		check: func(ctx context.Context, accts []Account) map[string]result {
			if !osx.Has("aws") {
				return nil
			}
			return eachLimited(accts, 4, func(a Account) (result, bool) {
				raw, err := run(ctx, "aws", "sts", "get-caller-identity", "--profile", a.ID, "--output", "json")
				if ctx.Err() != nil {
					return result{}, false
				}
				if err != nil {
					r := failed(err)
					if strings.Contains(strings.ToLower(err.Error()), "could not be found") || strings.Contains(err.Error(), "Unable to locate credentials") {
						r = result{State: "error", Problem: "No credentials for this profile"}
					}
					return r, true
				}
				var id struct{ Account, Arn string }
				_ = json.Unmarshal([]byte(raw), &id)
				d := []string{"account " + id.Account}
				if i := strings.LastIndex(id.Arn, ":"); i >= 0 {
					d = append(d, id.Arn[i+1:])
				}
				if a.meta != "" {
					d = append(d, a.meta)
				}
				return result{State: "ok", Detail: strings.Join(d, " · ")}, true
			})
		},
	}
}

// ---------- Vercel ----------

// Vercel's CLI keeps one login. sky keeps the others in folders of their own (-Q / --global-config
// points the CLI at one), and switching swaps the folders' files in and out.

func vercelDir() string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "com.vercel.cli")
	}
	return filepath.Join(envOr("XDG_DATA_HOME", filepath.Join(home, ".local", "share")), "com.vercel.cli")
}

// vercelStores are where saved Vercel logins wait: sky's own, and ~/.vercel-accounts (a
// folder of logins by name that people already keep).
func vercelStores() []string {
	return []string{filepath.Join(paths.Root(), "logins", "vercel"), filepath.Join(home, ".vercel-accounts")}
}

var vercelFiles = []string{"auth.json", "config.json"}

type vcLogin struct {
	Dir, UserID, Username, Email, Team string
	Mod                                time.Time
}

func readVercel(dir string) (vcLogin, bool) {
	p := filepath.Join(dir, "auth.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return vcLogin{}, false
	}
	var a struct {
		Token  string `json:"token"`
		UserID string `json:"userId"`
		User   struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Email    string `json:"email"`
		} `json:"cachedUser"`
	}
	if json.Unmarshal(b, &a) != nil || a.Token == "" {
		return vcLogin{}, false
	}
	v := vcLogin{Dir: dir, UserID: a.UserID, Username: a.User.Username, Email: a.User.Email}
	if v.UserID == "" {
		v.UserID = a.User.ID
	}
	if st, err := os.Stat(p); err == nil {
		v.Mod = st.ModTime()
	}
	if cb, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
		var c struct {
			CurrentTeam string                           `json:"currentTeam"`
			Slugs       map[string]struct{ Slug string } `json:"cachedTeamSlugs"`
			IDs         map[string]string                `json:"cachedTeamIds"`
		}
		if json.Unmarshal(cb, &c) == nil && c.CurrentTeam != "" {
			v.Team = c.Slugs[c.CurrentTeam].Slug
			for slug, id := range c.IDs {
				if v.Team == "" && id == c.CurrentTeam {
					v.Team = slug
				}
			}
		}
	}
	if v.UserID == "" {
		v.UserID = "dir:" + dir
	}
	return v, true
}

func (v vcLogin) name() string {
	switch {
	case v.Username != "":
		return v.Username
	case v.Email != "":
		return v.Email
	}
	return signedIn
}

func vercelSaved() []vcLogin {
	var out []vcLogin
	for _, root := range vercelStores() {
		ents, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.HasPrefix(e.Name(), "backup") {
				continue
			}
			if v, ok := readVercel(filepath.Join(root, e.Name())); ok {
				out = append(out, v)
			}
		}
	}
	return out
}

// vercelHome is the folder an account's login goes to when another one is switched in: the
// one already holding it, or a new one in sky's store named after it.
func vercelHome(v vcLogin) string {
	for _, s := range vercelSaved() {
		if s.UserID == v.UserID && s.Dir != v.Dir {
			return s.Dir
		}
	}
	base := slug(v.name())
	root := vercelStores()[0]
	dir := filepath.Join(root, base)
	for i := 2; exists(dir); i++ {
		dir = filepath.Join(root, fmt.Sprintf("%s-%d", base, i))
	}
	return dir
}

func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else if b.Len() > 0 {
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		return "account"
	}
	return strings.Trim(b.String(), "-.")
}

func copyLogin(from, to string, files []string) error {
	if err := os.MkdirAll(to, 0o700); err != nil {
		return err
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(from, f))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if err := writeFile(filepath.Join(to, f), b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// vercelStash copies the active login to its own folder, so switching or adding loses nothing.
func vercelStash() error {
	active, ok := readVercel(vercelDir())
	if !ok {
		return nil
	}
	return copyLogin(vercelDir(), vercelHome(active), vercelFiles)
}

func inStore(dir string) bool {
	for _, root := range vercelStores() {
		if rel, err := filepath.Rel(root, dir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !strings.Contains(rel, string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func vercelTool() *tool {
	return &tool{
		id: "vercel", label: "Vercel", icon: "vercel", cli: "vercel",
		where: tilde(vercelDir()) + "; other accounts in " + tilde(vercelStores()[0]) + " and ~/.vercel-accounts",
		add:   "vercel login", get: "https://vercel.com/docs/cli",
		switchHint: "Don't switch: run a saved account with `vercel -Q <its folder>`, and pick a team with `--scope <team>`.",
		scan: func(context.Context) ([]Account, error) {
			var out []Account
			active, ok := readVercel(vercelDir())
			if ok {
				a := Account{ID: active.UserID, Name: active.name(), Active: true, Use: "vercel …", Relogin: "vercel login"}
				if active.Team != "" {
					a.Detail = "team " + active.Team
				}
				out = append(out, a)
			}
			seen := map[string]vcLogin{}
			for _, s := range vercelSaved() {
				if ok && s.UserID == active.UserID {
					continue
				}
				if prev, dup := seen[s.UserID]; !dup || s.Mod.After(prev.Mod) {
					seen[s.UserID] = s
				}
			}
			saved := make([]vcLogin, 0, len(seen))
			for _, s := range seen {
				saved = append(saved, s)
			}
			sort.Slice(saved, func(i, j int) bool { return saved[i].name() < saved[j].name() })
			for _, s := range saved {
				q := shqPath(s.Dir)
				a := Account{ID: s.UserID, Name: s.name(), Kind: "saved", Saved: s.Dir, Use: "vercel -Q " + q + " …", Relogin: "vercel login -Q " + q}
				if base := filepath.Base(s.Dir); base != slug(s.name()) {
					a.Kind = "saved as " + base // the name you gave its folder
				}
				if s.Team != "" {
					a.Detail = "team " + s.Team
				}
				out = append(out, a)
			}
			return out, nil
		},
		check: func(ctx context.Context, accts []Account) map[string]result {
			if !osx.Has("vercel") {
				return nil
			}
			return eachLimited(accts, 3, func(a Account) (result, bool) {
				args := []string{"whoami"}
				if a.Saved != "" {
					args = append(args, "-Q", a.Saved)
				}
				out, err := run(ctx, "vercel", args...)
				if ctx.Err() != nil {
					return result{}, false
				}
				if err != nil {
					return failed(err), true
				}
				r := result{State: "ok"}
				if lines := strings.Fields(strings.TrimSpace(out)); len(lines) > 0 {
					r.Name = lines[len(lines)-1]
				}
				return r, true
			})
		},
		use: func(_ context.Context, a Account) error {
			if a.Saved == "" {
				return nil
			}
			if err := vercelStash(); err != nil {
				return fmt.Errorf("couldn't put the current login aside: %w", err)
			}
			return copyLogin(a.Saved, vercelDir(), vercelFiles)
		},
		remove: func(ctx context.Context, a Account) error {
			if a.Active {
				_, err := run(ctx, "vercel", "logout")
				return err
			}
			if !inStore(a.Saved) {
				return fmt.Errorf("%s isn't one of the saved logins", tilde(a.Saved))
			}
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			_, _ = run(c, "vercel", "logout", "-Q", a.Saved) // ends the token at Vercel too, when it can
			return os.RemoveAll(a.Saved)
		},
		prepare: func(context.Context) error {
			if err := vercelStash(); err != nil {
				return fmt.Errorf("couldn't put the current login aside: %w", err)
			}
			err := os.Remove(filepath.Join(vercelDir(), "auth.json")) // so vercel login signs in someone new
			if os.IsNotExist(err) {
				err = nil
			}
			return err
		},
	}
}

// ---------- Modal ----------

func modalTool() *tool {
	path := envOr("MODAL_CONFIG_PATH", filepath.Join(home, ".modal.toml"))
	return &tool{
		id: "modal", label: "Modal", icon: "modal", cli: "modal",
		where: tilde(path), add: "modal token new --profile {name}", addName: "profile", get: "https://modal.com/docs/guide",
		switchHint: "modal profile activate <profile>",
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, nil
			}
			secs := parseINI(string(b))
			active := os.Getenv("MODAL_PROFILE")
			if active == "" {
				for _, s := range secs {
					if s.Keys["active"] == "true" {
						active = s.Name
					}
				}
			}
			var out []Account
			for _, s := range secs {
				if s.Keys["token_id"] == "" {
					continue
				}
				out = append(out, Account{ID: s.Name, Name: s.Name, Relogin: "modal token new --profile " + shq(s.Name)})
			}
			if active == "" && len(out) == 1 {
				active = out[0].ID
			}
			for i := range out {
				out[i].Active = out[i].ID == active
				if out[i].Active {
					out[i].Use = "modal …"
				} else {
					out[i].Use = "MODAL_PROFILE=" + shq(out[i].ID) + " modal …"
				}
			}
			return out, nil
		},
		check: func(ctx context.Context, accts []Account) map[string]result {
			raw, err := run(ctx, "modal", "profile", "list", "--json")
			if err != nil {
				return nil
			}
			var ps []struct {
				Name      string `json:"name"`
				Workspace string `json:"workspace"`
			}
			if json.Unmarshal([]byte(raw), &ps) != nil {
				return nil
			}
			out := map[string]result{}
			for _, p := range ps {
				if p.Workspace == "" || strings.Contains(strings.ToLower(p.Workspace), "unknown") {
					out[p.Name] = result{State: "expired", Problem: "Signed out: Modal didn't accept the token"}
				} else {
					out[p.Name] = result{State: "ok", Detail: "workspace " + p.Workspace}
				}
			}
			return out
		},
		use: func(ctx context.Context, a Account) error {
			_, err := run(ctx, "modal", "profile", "activate", a.ID)
			return err
		},
		remove: func(_ context.Context, a Account) error {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			next, ok := removeSection(string(b), a.ID)
			if !ok {
				return fmt.Errorf("no profile %s in %s", a.ID, tilde(path))
			}
			_ = writeFile(filepath.Join(paths.State(), "backups", "modal.toml-"+time.Now().Format("20060102-150405")), b, 0o600)
			return writeFile(path, []byte(next), 0o600)
		},
	}
}

// ---------- Kubernetes ----------

func kubeName(ctx string) (name, detail string) {
	if strings.HasPrefix(ctx, "gke_") {
		if p := strings.SplitN(ctx, "_", 4); len(p) == 4 {
			return p[3], "GKE · " + p[1] + " · " + p[2]
		}
	}
	if strings.HasPrefix(ctx, "arn:aws:eks:") {
		if p := strings.Split(ctx, ":"); len(p) >= 6 {
			return strings.TrimPrefix(p[5], "cluster/"), "EKS · " + p[4] + " · " + p[3]
		}
	}
	return ctx, ""
}

func kubeTool() *tool {
	return &tool{
		id: "kubernetes", label: "Kubernetes", icon: "kubernetes", cli: "kubectl", quiet: true,
		where: envOr("KUBECONFIG", "~/.kube/config"), switchHint: "kubectl config use-context <context>",
		scan: func(ctx context.Context) ([]Account, error) {
			if !osx.Has("kubectl") {
				return nil, nil
			}
			raw, err := run(ctx, "kubectl", "config", "view", "-o", "json")
			if err != nil {
				return nil, err
			}
			var v struct {
				Current  string `json:"current-context"`
				Contexts []struct {
					Name    string `json:"name"`
					Context struct {
						Cluster   string `json:"cluster"`
						Namespace string `json:"namespace"`
					} `json:"context"`
				} `json:"contexts"`
			}
			if err := json.Unmarshal([]byte(raw), &v); err != nil {
				return nil, err
			}
			var out []Account
			for _, c := range v.Contexts {
				name, detail := kubeName(c.Name)
				if detail == "" && c.Context.Cluster != "" && c.Context.Cluster != c.Name {
					detail = "cluster " + c.Context.Cluster
				}
				if c.Context.Namespace != "" {
					detail = strings.TrimPrefix(detail+" · namespace "+c.Context.Namespace, " · ")
				}
				a := Account{ID: c.Name, Name: name, Detail: detail, Active: c.Name == v.Current, Use: "kubectl --context " + shq(c.Name) + " …"}
				if a.Active {
					a.Use = "kubectl …"
				}
				out = append(out, a)
			}
			return out, nil
		},
		use: func(ctx context.Context, a Account) error {
			_, err := run(ctx, "kubectl", "config", "use-context", a.ID)
			return err
		},
		remove: func(ctx context.Context, a Account) error {
			_, err := run(ctx, "kubectl", "config", "delete-context", a.ID)
			return err
		},
	}
}

// ---------- Azure ----------

func azureTool() *tool {
	dir := envOr("AZURE_CONFIG_DIR", filepath.Join(home, ".azure"))
	return &tool{
		id: "azure", label: "Microsoft Azure", icon: "azure", cli: "az", cloud: true,
		where: tilde(dir), add: "az login", get: "https://learn.microsoft.com/cli/azure/install-azure-cli",
		switchHint: "az account set --subscription <id>",
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(filepath.Join(dir, "azureProfile.json"))
			if err != nil {
				return nil, nil
			}
			b = []byte(strings.TrimPrefix(string(b), "\xef\xbb\xbf"))
			var v struct {
				Subs []struct {
					ID, Name, State string
					IsDefault       bool                  `json:"isDefault"`
					User            struct{ Name string } `json:"user"`
				} `json:"subscriptions"`
			}
			if err := json.Unmarshal(b, &v); err != nil {
				return nil, err
			}
			var out []Account
			for _, s := range v.Subs {
				a := Account{ID: s.ID, Name: s.Name, Detail: s.User.Name, Active: s.IsDefault, Kind: "subscription", Relogin: "az login"}
				if s.State != "" && s.State != "Enabled" {
					a.State, a.Problem = "error", "Subscription is "+strings.ToLower(s.State)
				}
				a.Use = "az … --subscription " + shq(s.ID)
				if a.Active {
					a.Use = "az …"
				}
				out = append(out, a)
			}
			return out, nil
		},
		use: func(ctx context.Context, a Account) error {
			_, err := run(ctx, "az", "account", "set", "--subscription", a.ID)
			return err
		},
	}
}

// ---------- tools with one login, who it is known only by asking ----------

// single makes a tool that has one login, found by a file, whose name a check fills in.
func single(id, label, icon, cli string, file func() string, signedInFile func(string) bool, whoami []string, parse func(string) string, add, logout string) *tool {
	t := &tool{id: id, label: label, icon: icon, cli: cli, where: tilde(file()), add: add, single: true}
	t.scan = func(context.Context) ([]Account, error) {
		p := file()
		b, err := os.ReadFile(p)
		if err != nil || !signedInFile(string(b)) {
			return nil, nil
		}
		return []Account{{ID: "default", Name: signedIn, Active: true, Use: cli + " …", Relogin: add}}, nil
	}
	if whoami != nil {
		t.check = func(ctx context.Context, accts []Account) map[string]result {
			out, err := run(ctx, whoami[0], whoami[1:]...)
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return map[string]result{"default": failed(err)}
			}
			r := result{State: "ok", Name: parse(stripANSI(out))}
			if r.Name == "" {
				r.Name = signedIn
			}
			return map[string]result{"default": r}
		}
	}
	if logout != "" {
		t.remove = func(ctx context.Context, _ Account) error {
			f := strings.Fields(logout)
			_, err := run(ctx, f[0], f[1:]...)
			return err
		}
	}
	return t
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")

func stripANSI(s string) string { return ansi.ReplaceAllString(s, "") }

var emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

func firstEmail(s string) string { return strings.TrimRight(emailRe.FindString(s), ".") }

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func flyTool() *tool {
	file := func() string {
		return filepath.Join(envOr("FLY_CONFIG_DIR", filepath.Join(home, ".fly")), "config.yml")
	}
	t := single("fly", "Fly.io", "fly", "fly", file,
		func(s string) bool { return regexp.MustCompile(`(?m)^access_token:\s*\S`).MatchString(s) },
		[]string{"fly", "auth", "whoami", "--json"},
		func(out string) string {
			var v struct{ Email string }
			if json.Unmarshal([]byte(out), &v) == nil && v.Email != "" {
				return v.Email
			}
			return firstEmail(out)
		}, "fly auth login", "fly auth logout")
	t.installed, t.get = hasAny("fly", "flyctl"), "https://fly.io/docs/flyctl/install/"
	if !osx.Has("fly") && osx.Has("flyctl") {
		t.cli = "flyctl"
	}
	return t
}

func wranglerFile() string {
	cands := []string{filepath.Join(xdgConfig(), ".wrangler", "config", "default.toml"), filepath.Join(home, ".wrangler", "config", "default.toml")}
	if runtime.GOOS == "darwin" {
		cands = append([]string{filepath.Join(home, "Library", "Preferences", ".wrangler", "config", "default.toml")}, cands...)
	}
	for _, c := range cands {
		if exists(c) {
			return c
		}
	}
	return cands[0]
}

func cloudflareTool() *tool {
	t := single("cloudflare", "Cloudflare", "cloudflare", "wrangler", wranglerFile,
		func(s string) bool {
			return regexp.MustCompile(`(?m)^(oauth_token|api_token)\s*=\s*"?\S`).MatchString(s)
		},
		[]string{"wrangler", "whoami"}, firstEmail, "wrangler login", "wrangler logout")
	t.get = "https://developers.cloudflare.com/workers/wrangler/install-and-update/"
	return t
}

func railwayTool() *tool {
	t := single("railway", "Railway", "railway", "railway", func() string { return filepath.Join(home, ".railway", "config.json") },
		func(s string) bool {
			var v struct{ User struct{ Token string } }
			return json.Unmarshal([]byte(s), &v) == nil && v.User.Token != ""
		},
		[]string{"railway", "whoami"},
		func(out string) string {
			if e := firstEmail(out); e != "" {
				return e
			}
			return strings.TrimSpace(strings.TrimPrefix(lastLine(out), "Logged in as"))
		}, "railway login", "railway logout")
	t.get = "https://docs.railway.com/guides/cli"
	return t
}

func supabaseTool() *tool {
	t := single("supabase", "Supabase", "supabase", "supabase", func() string { return filepath.Join(home, ".supabase", "access-token") },
		func(s string) bool { return strings.TrimSpace(s) != "" }, nil, nil, "supabase login", "")
	t.get = "https://supabase.com/docs/guides/local-development/cli/getting-started"
	return t
}

// ---------- tools whose files say who is signed in ----------

func firebaseTool() *tool {
	path := filepath.Join(xdgConfig(), "configstore", "firebase-tools.json")
	return &tool{
		id: "firebase", label: "Firebase", icon: "firebase", cli: "firebase", where: tilde(path), add: "firebase login:add",
		switchHint: "Pick the account per command with `firebase --account <email>`.",
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, nil
			}
			type user struct{ Email string }
			var v struct {
				User  user `json:"user"`
				Extra []struct {
					User user `json:"user"`
				} `json:"additionalAccounts"`
			}
			if json.Unmarshal(b, &v) != nil || v.User.Email == "" {
				return nil, nil
			}
			out := []Account{{ID: v.User.Email, Name: v.User.Email, Active: true, Use: "firebase …", Relogin: "firebase login --reauth"}}
			for _, x := range v.Extra {
				if x.User.Email != "" {
					out = append(out, Account{ID: x.User.Email, Name: x.User.Email, Use: "firebase --account " + shq(x.User.Email) + " …"})
				}
			}
			return out, nil
		},
	}
}

func huggingfaceTool() *tool {
	dir := envOr("HF_HOME", filepath.Join(envOr("XDG_CACHE_HOME", filepath.Join(home, ".cache")), "huggingface"))
	tokenPath := envOr("HF_TOKEN_PATH", filepath.Join(dir, "token"))
	return &tool{
		id: "huggingface", label: "Hugging Face", icon: "huggingface", cli: "hf", where: tilde(dir), add: "hf auth login",
		installed:  hasAny("hf", "huggingface-cli"),
		switchHint: "hf auth switch --token-name <name>",
		scan: func(context.Context) ([]Account, error) {
			tok, _ := os.ReadFile(tokenPath)
			active := strings.TrimSpace(string(tok))
			var out []Account
			if b, err := os.ReadFile(filepath.Join(dir, "stored_tokens")); err == nil {
				for _, s := range parseINI(string(b)) {
					v := s.Keys["hf_token"]
					if v == "" {
						continue
					}
					a := Account{ID: s.Name, Name: s.Name, Active: v == active}
					if a.Active {
						a.Use = "hf …"
					}
					out = append(out, a)
				}
			}
			if len(out) == 0 && active != "" {
				out = append(out, Account{ID: "default", Name: signedIn, Active: true, Use: "hf …"})
			}
			return out, nil
		},
		use: func(ctx context.Context, a Account) error {
			_, err := run(ctx, "hf", "auth", "switch", "--token-name", a.ID)
			return err
		},
	}
}

func stripeTool() *tool {
	path := filepath.Join(xdgConfig(), "stripe", "config.toml")
	return &tool{
		id: "stripe", label: "Stripe", icon: "stripe", cli: "stripe", where: tilde(path),
		add: "stripe login --project-name {name}", addName: "project",
		switchHint: "Pick the account per command with `stripe --project-name <project>`.",
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, nil
			}
			var out []Account
			for _, s := range parseINI(string(b)) {
				k := s.Keys
				if k["account_id"] == "" && k["test_mode_api_key"] == "" && k["live_mode_api_key"] == "" {
					continue
				}
				a := Account{ID: s.Name, Name: s.Name, Active: s.Name == "default", Detail: k["account_id"], Relogin: "stripe login --project-name " + shq(s.Name)}
				if n := k["display_name"]; n != "" {
					a.Name, a.Detail = n, strings.TrimPrefix(s.Name+" · "+k["account_id"], "default · ")
				}
				a.Use = "stripe --project-name " + shq(s.Name) + " …"
				if a.Active {
					a.Use = "stripe …"
				}
				out = append(out, a)
			}
			return out, nil
		},
		remove: func(ctx context.Context, a Account) error {
			_, err := run(ctx, "stripe", "logout", "--project-name", a.ID)
			return err
		},
	}
}

func codexTool() *tool {
	path := filepath.Join(envOr("CODEX_HOME", filepath.Join(home, ".codex")), "auth.json")
	return &tool{
		id: "codex", label: "Codex", icon: "openai", cli: "codex", where: tilde(path), add: "codex login", single: true,
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, nil
			}
			var v struct {
				Key    *string `json:"OPENAI_API_KEY"`
				Tokens *struct {
					ID string `json:"id_token"`
				} `json:"tokens"`
			}
			if json.Unmarshal(b, &v) != nil {
				return nil, nil
			}
			if v.Tokens != nil && v.Tokens.ID != "" {
				// Who it is comes from the sign-in's identity claims (the payload of id_token),
				// not from anything that grants access.
				email, plan := jwtIdentity(v.Tokens.ID)
				a := Account{ID: "chatgpt", Name: email, Kind: "ChatGPT", Active: true, Use: "codex …", Relogin: "codex login"}
				if a.Name == "" {
					a.Name = signedIn
				}
				if plan != "" {
					a.Detail = strings.ToUpper(plan[:1]) + plan[1:] + " plan"
				}
				return []Account{a}, nil
			}
			if v.Key != nil && *v.Key != "" {
				return []Account{{ID: "apikey", Name: "API key", Kind: "API key", Active: true, Use: "codex …", Relogin: "codex login"}}, nil
			}
			return nil, nil
		},
	}
}

func jwtIdentity(tok string) (email, plan string) {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return "", ""
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", ""
	}
	var c struct {
		Email string `json:"email"`
		Auth  struct {
			Plan string `json:"chatgpt_plan_type"`
		} `json:"https://api.openai.com/auth"`
	}
	_ = json.Unmarshal(b, &c)
	return c.Email, c.Auth.Plan
}

func expoTool() *tool {
	path := filepath.Join(home, ".expo", "state.json")
	return &tool{
		id: "expo", label: "Expo", icon: "expo", cli: "eas", where: tilde(path), add: "eas login",
		installed: hasAny("eas", "expo"), quiet: true, single: true,
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, nil
			}
			var v struct {
				Auth struct{ Username string } `json:"auth"`
			}
			if json.Unmarshal(b, &v) != nil || v.Auth.Username == "" {
				return nil, nil
			}
			return []Account{{ID: v.Auth.Username, Name: v.Auth.Username, Active: true, Use: "eas …", Relogin: "eas login"}}, nil
		},
		remove: func(ctx context.Context, _ Account) error {
			_, err := run(ctx, "eas", "logout")
			return err
		},
	}
}

// ---------- registries: every one signed in is used at once ----------

func registryName(u string) string {
	h := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://"), "/")
	h, _, _ = strings.Cut(h, "/")
	switch {
	case h == "index.docker.io" || h == "registry-1.docker.io" || h == "docker.io":
		return "Docker Hub"
	case h == "registry.npmjs.org":
		return "npmjs.com"
	case strings.Contains(h, ".dkr.ecr."):
		p := strings.Split(h, ".")
		if len(p) >= 4 {
			return "ECR " + p[0] + " · " + p[3]
		}
	}
	return h
}

func dockerTool() *tool {
	dir := envOr("DOCKER_CONFIG", filepath.Join(home, ".docker"))
	path := filepath.Join(dir, "config.json")
	return &tool{
		id: "docker", label: "Docker", icon: "docker", cli: "docker", where: tilde(path), add: "docker login", quiet: true,
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, nil
			}
			var v struct {
				Auths      map[string]json.RawMessage `json:"auths"`
				CredsStore string                     `json:"credsStore"`
			}
			if json.Unmarshal(b, &v) != nil {
				return nil, nil
			}
			var out []Account
			for u := range v.Auths {
				if strings.HasSuffix(u, "access-token") || strings.HasSuffix(u, "refresh-token") {
					continue
				}
				out = append(out, Account{ID: u, Name: registryName(u)})
			}
			sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
			return out, nil
		},
		check: func(ctx context.Context, accts []Account) map[string]result {
			// The credential helper lists who is signed in to each registry (user names only).
			b, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			var v struct {
				CredsStore string `json:"credsStore"`
			}
			_ = json.Unmarshal(b, &v)
			if v.CredsStore == "" || !osx.Has("docker-credential-"+v.CredsStore) {
				return nil
			}
			raw, err := run(ctx, "docker-credential-"+v.CredsStore, "list")
			if err != nil {
				return nil
			}
			var users map[string]string
			if json.Unmarshal([]byte(raw), &users) != nil {
				return nil
			}
			out := map[string]result{}
			for _, a := range accts {
				if u := users[a.ID]; u != "" && u != "<token>" {
					out[a.ID] = result{State: "ok", Detail: "user " + u}
				}
			}
			return out
		},
		remove: func(ctx context.Context, a Account) error {
			_, err := run(ctx, "docker", "logout", a.ID)
			return err
		},
	}
}

var npmAuthLine = regexp.MustCompile(`^\s*//([^:]+?)/?:_(authToken|auth|password)\s*=`)
var npmScopeLine = regexp.MustCompile(`^\s*(@[^:]+):registry\s*=\s*(\S+)`)

func npmTool() *tool {
	path := envOr("NPM_CONFIG_USERCONFIG", filepath.Join(home, ".npmrc"))
	return &tool{
		id: "npm", label: "npm", icon: "npm", cli: "npm", where: tilde(path), add: "npm login", quiet: true,
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, nil
			}
			scopes := map[string][]string{}
			var hosts []string
			seen := map[string]bool{}
			for _, line := range strings.Split(string(b), "\n") {
				if m := npmScopeLine.FindStringSubmatch(line); m != nil {
					h := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(m[2], "https://"), "http://"), "/")
					scopes[h] = append(scopes[h], m[1])
				}
				if m := npmAuthLine.FindStringSubmatch(line); m != nil && !seen[m[1]] {
					seen[m[1]] = true
					hosts = append(hosts, m[1])
				}
			}
			var out []Account
			for _, h := range hosts {
				a := Account{ID: h, Name: registryName(h)}
				if s := scopes[h]; len(s) > 0 {
					a.Detail = "for " + strings.Join(s, ", ")
				}
				out = append(out, a)
			}
			return out, nil
		},
	}
}

func kaggleTool() *tool {
	dir := envOr("KAGGLE_CONFIG_DIR", filepath.Join(home, ".kaggle"))
	return &tool{
		id: "kaggle", label: "Kaggle", icon: "kaggle", cli: "kaggle", where: tilde(filepath.Join(dir, "kaggle.json")), quiet: true, single: true,
		installed: func() bool { return osx.Has("kaggle") || exists(filepath.Join(dir, "kaggle.json")) },
		scan: func(context.Context) ([]Account, error) {
			b, err := os.ReadFile(filepath.Join(dir, "kaggle.json"))
			if err != nil {
				return nil, nil
			}
			var v struct{ Username string }
			if json.Unmarshal(b, &v) != nil || v.Username == "" {
				return nil, nil
			}
			return []Account{{ID: v.Username, Name: v.Username, Active: true, Use: "kaggle …"}}, nil
		},
	}
}
