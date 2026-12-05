package engine

import (
	"context"
	"strings"
	"sync"
	"time"

	"skybuild/internal/config"
	"skybuild/internal/logins"
	"skybuild/internal/model"
)

// CLI logins: every command-line tool signed in on this computer and its accounts (see
// internal/logins). Each listing also brings the agents' cli-logins skill up to date.

func loginNotes(c *config.Config) map[string]logins.Note {
	if c.LoginNotes == nil {
		return map[string]logins.Note{}
	}
	return c.LoginNotes
}

var skillMu sync.Mutex

// tellAgents writes (or, turned off, removes) the cli-logins skill from a listing.
func tellAgents(c *config.Config, tools []logins.Tool) {
	skillMu.Lock()
	defer skillMu.Unlock()
	if !c.Settings.AgentLoginsOn() {
		_ = logins.RemoveSkill()
		return
	}
	_ = logins.WriteSkill(logins.Context(tools, time.Now()))
}

// Logins lists every CLI signed in here, with your labels and what the last check found.
func (e *Engine) Logins(ctx context.Context) ([]logins.Tool, error) {
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	tools := logins.List(ctx, loginNotes(c))
	tellAgents(c, tools)
	return tools, nil
}

// CheckLogins asks every service whether each account still works.
func (e *Engine) CheckLogins(ctx context.Context) ([]logins.Tool, error) {
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	tools := logins.Check(ctx, loginNotes(c))
	tellAgents(c, tools)
	return tools, nil
}

// LoginsChecked is when accounts were last checked (zero if never).
func (e *Engine) LoginsChecked() time.Time { return logins.LastCheck() }

// UseLogin makes an account the one its tool uses.
func (e *Engine) UseLogin(ctx context.Context, tool, account string) error {
	if err := logins.Use(ctx, tool, account); err != nil {
		return err
	}
	_, _ = e.Logins(ctx)
	return nil
}

// RemoveLogin signs an account out of its tool.
func (e *Engine) RemoveLogin(ctx context.Context, tool, account string) error {
	if err := logins.Remove(ctx, tool, account); err != nil {
		return err
	}
	_, _ = e.Logins(ctx)
	return nil
}

// LoginCommand is what to run in a terminal to add an account (account "") or sign one in again.
func (e *Engine) LoginCommand(ctx context.Context, tool, account, name string) (string, error) {
	return logins.Command(ctx, tool, account, name)
}

// SetLoginNote keeps your name for an account and what it is for; agents are told both.
func (e *Engine) SetLoginNote(ctx context.Context, tool, account, label, note string) error {
	label, note = strings.TrimSpace(label), strings.TrimSpace(note)
	err := config.Update(func(c *config.Config) error {
		if c.LoginNotes == nil {
			c.LoginNotes = map[string]model.LoginNote{}
		}
		k := logins.NoteKey(tool, account)
		if label == "" && note == "" {
			delete(c.LoginNotes, k)
		} else {
			c.LoginNotes[k] = model.LoginNote{Label: label, Note: note}
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, _ = e.Logins(ctx)
	return nil
}

// AgentLogins reports whether agents are told about the logins.
func (e *Engine) AgentLogins() bool {
	c, err := config.Load()
	return err != nil || c.Settings.AgentLoginsOn()
}

// SetAgentLogins turns the cli-logins skill on or off.
func (e *Engine) SetAgentLogins(ctx context.Context, on bool) error {
	if err := config.Update(func(c *config.Config) error {
		c.Settings.AgentLogins = &on
		return nil
	}); err != nil {
		return err
	}
	_, err := e.Logins(ctx)
	return err
}

// LoginsContext is what agents are told, as they read it.
func (e *Engine) LoginsContext(ctx context.Context) (string, error) {
	c, err := config.Load()
	if err != nil {
		return "", err
	}
	return logins.Context(logins.List(ctx, loginNotes(c)), time.Now()), nil
}
