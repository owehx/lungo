package logins

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// What agents are told. The logins become a skill, cli-logins: Claude Code (and Codex, when
// it keeps skills) reads its one-line description always and the rest only when a task needs
// an account. It names accounts and how to use each one; no token or key is ever in it.

// SkillName is the skill's folder name.
const SkillName = "cli-logins"

const skillMark = "<!-- written by Lungo: edits here are replaced; change it in Lungo → Accounts → CLI logins -->"

// SkillDirs are the skills folders the file goes to: Claude Code's, and the shared agents
// folder when this computer has one.
func SkillDirs() []string {
	dirs := []string{filepath.Join(claudeDir(), "skills")}
	if os.Getenv("CLAUDE_CONFIG_DIR") != "" {
		return dirs // a Claude Code set up apart from the usual one: leave the shared folder be
	}
	for _, d := range []string{filepath.Join(home, ".agents", "skills"), filepath.Join(home, ".codex", "skills")} {
		if exists(d) {
			dirs = append(dirs, d)
			break
		}
	}
	return dirs
}

func claudeDir() string { return envOr("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude")) }

// Context is the skill: every signed-in tool, its accounts, which is active and how to run one
// command as any of them.
func Context(tools []Tool, now time.Time) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: " + SkillName + "\n")
	b.WriteString("description: Which accounts the command-line tools on this computer are signed in to (")
	var names []string
	for _, t := range tools {
		if len(t.Accounts) > 0 {
			names = append(names, t.Label)
		}
	}
	b.WriteString(strings.Join(first(names, 8), ", "))
	b.WriteString("…), which one each uses now, and how to run a command as a specific account without switching. Read it before a gh, gcloud, aws, vercel, modal, kubectl or other CLI command where the account, project, team or workspace matters, or when a command fails with a permission or sign-in error.\n")
	b.WriteString("---\n\n")
	b.WriteString(skillMark + "\n\n")
	b.WriteString("# CLI logins\n\n")
	fmt.Fprintf(&b, "The accounts each command-line tool here is signed in to, kept current by Lungo (last updated %s). ", now.Format("2006-01-02 15:04"))
	b.WriteString("Machines Lungo syncs get the same logins, except Vercel's saved accounts, which stay on the Mac.\n\n")
	b.WriteString("Rules:\n")
	b.WriteString("- Run one command as an account with the form under \"As this account\". Don't switch the active account to do it: other sessions on this computer share it. Switch only when asked to.\n")
	b.WriteString("- Never print, copy or move tokens or key files. The commands below read credentials from where each tool keeps them.\n")
	b.WriteString("- An account marked signed out or with a problem won't work: say so and give its sign-in command for the person to run; don't try to sign in yourself.\n")
	b.WriteString("- When unsure which account fits (a GitHub org, a cloud project), check the notes first, then ask.\n\n")
	for _, t := range tools {
		if len(t.Accounts) == 0 {
			continue
		}
		fmt.Fprintf(&b, "## %s (`%s`)\n\n", t.Label, t.CLI)
		active := ""
		for _, a := range t.Accounts {
			if a.Active && len(t.Accounts) > 1 {
				active = a.Name
			}
		}
		if active != "" {
			fmt.Fprintf(&b, "Active: **%s**.", active)
			if strings.HasPrefix(t.Switch, t.CLI+" ") {
				fmt.Fprintf(&b, " To switch for good: `%s`.", t.Switch)
			} else if t.Switch != "" {
				b.WriteString(" " + t.Switch)
			}
			b.WriteString("\n\n")
		}
		b.WriteString("| Account | About | As this account |\n|---|---|---|\n")
		for _, a := range t.Accounts {
			name := a.Name
			if a.Label != "" {
				name = a.Label + " (" + a.Name + ")"
			}
			if a.Active && len(t.Accounts) > 1 {
				name += " · active"
			}
			var about []string
			for _, s := range []string{a.Kind, a.Detail} {
				if s != "" && s != "saved" { // "saved as work" says which folder; plain "saved" says nothing
					about = append(about, s)
				}
			}
			switch a.State {
			case "expired":
				about = append(about, "**signed out**: `"+a.Relogin+"`")
			case "error":
				about = append(about, "**problem**: "+a.Problem)
			}
			if a.Note != "" {
				about = append(about, "note: "+a.Note)
			}
			use := "—"
			if a.Use != "" {
				use = "`" + a.Use + "`"
			}
			fmt.Fprintf(&b, "| %s | %s | %s |\n", cell(name), cell(strings.Join(about, "; ")), cell(use))
		}
		b.WriteString("\n")
	}
	b.WriteString("To see what is signed in where you are running (a machine may differ from the Mac): `gh auth status`, `gcloud auth list`, `aws configure list-profiles`, `vercel whoami`, `modal profile list`, `kubectl config get-contexts`.\n")
	return b.String()
}

func first(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func cell(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "|", `\|`), "\n", " ") }

// WriteSkill puts the skill where agents find it, rewriting only when it changed (ignoring the
// time stamp, so an unchanged list doesn't touch the file and set off a sync).
func WriteSkill(content string) error {
	var firstErr error
	for _, dir := range SkillDirs() {
		p := filepath.Join(dir, SkillName, "SKILL.md")
		if old, err := os.ReadFile(p); err == nil {
			if !bytes.Contains(old, []byte(skillMark)) {
				continue // someone's own skill by that name: leave it
			}
			if sameButTime(string(old), content) {
				continue
			}
		}
		if err := writeFile(p, []byte(content), 0o644); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RemoveSkill takes the skill away again (only the one Lungo wrote).
func RemoveSkill() error {
	for _, dir := range SkillDirs() {
		d := filepath.Join(dir, SkillName)
		b, err := os.ReadFile(filepath.Join(d, "SKILL.md"))
		if err != nil || !bytes.Contains(b, []byte(skillMark)) {
			continue
		}
		if err := os.RemoveAll(d); err != nil {
			return err
		}
	}
	return nil
}

// SkillPath is the skill file Claude Code reads.
func SkillPath() string { return filepath.Join(claudeDir(), "skills", SkillName, "SKILL.md") }

func sameButTime(a, b string) bool {
	strip := func(s string) string {
		if i := strings.Index(s, "(last updated "); i >= 0 {
			if j := strings.Index(s[i:], ")"); j >= 0 {
				return s[:i] + s[i+j:]
			}
		}
		return s
	}
	return strip(a) == strip(b)
}
