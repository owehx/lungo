package main

import (
	"context"
	"time"

	"skybuild/internal/logins"
)

// CLI logins (Accounts → CLI logins): every command-line tool signed in here and its
// accounts. Listing is local and quick; checking asks each service and takes a few seconds.

func (a *App) Logins() ([]logins.Tool, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()
	return a.eng.Logins(ctx)
}

func (a *App) CheckLogins() ([]logins.Tool, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 60*time.Second)
	defer cancel()
	return a.eng.CheckLogins(ctx)
}

// LoginsChecked is when accounts were last checked, in unix ms (0 = never).
func (a *App) LoginsChecked() int64 {
	t := a.eng.LoginsChecked()
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func (a *App) UseLogin(tool, account string) error {
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	return a.eng.UseLogin(ctx, tool, account)
}

func (a *App) RemoveLogin(tool, account string) error {
	ctx, cancel := context.WithTimeout(a.ctx, 45*time.Second)
	defer cancel()
	return a.eng.RemoveLogin(ctx, tool, account)
}

// LoginCommand is the command a terminal pane runs to add an account (account "") or to
// sign one in again; the page opens the pane.
func (a *App) LoginCommand(tool, account, name string) (string, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()
	return a.eng.LoginCommand(ctx, tool, account, name)
}

func (a *App) SetLoginNote(tool, account, label, note string) error {
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()
	return a.eng.SetLoginNote(ctx, tool, account, label, note)
}

func (a *App) AgentLogins() bool { return a.eng.AgentLogins() }

func (a *App) SetAgentLogins(on bool) error {
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()
	return a.eng.SetAgentLogins(ctx, on)
}

// LoginsContext is what agents are told, and where the file is.
func (a *App) LoginsContext() (LoginsContext, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()
	s, err := a.eng.LoginsContext(ctx)
	return LoginsContext{Text: s, Path: logins.SkillPath(), On: a.eng.AgentLogins()}, err
}

type LoginsContext struct {
	Text string `json:"text"`
	Path string `json:"path"`
	On   bool   `json:"on"`
}

// keepLoginsCurrent keeps the agents' skill in step with the logins when nobody opens the
// page: a quick listing every ten minutes, and a check with each service every six hours.
func (a *App) keepLoginsCurrent(ctx context.Context) {
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if time.Since(a.eng.LoginsChecked()) > 6*time.Hour {
		c2, cancel2 := context.WithTimeout(ctx, 90*time.Second)
		defer cancel2()
		_, _ = a.eng.CheckLogins(c2)
		return
	}
	_, _ = a.eng.Logins(c)
}
