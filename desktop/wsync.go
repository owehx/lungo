package main

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"skybuild/internal/control"
	"skybuild/internal/engine"
	"skybuild/internal/wsync"
)

// Synced folders (engine.KeepSynced): while Lungo runs, the primary window keeps every pair in
// sync — a folder here and on a machine, the same both ways (code, git, Claude conversations).
// The other windows read how it is doing from the status each pair publishes.

var textsOnce sync.Once

type syncedRuns struct {
	mu      sync.Mutex
	running map[string]context.CancelFunc
	failed  map[string]string
	clipFor string             // the machines images copied here go to (engine.ShareClipboard)
	clipEnd context.CancelFunc // stops that
}

// keepSynced starts pairs that aren't being kept in sync here and stops ones that were removed
// (or all of them, when this window stops being the primary one).
func (p *poller) keepSynced(ctx context.Context) {
	if p.followsMirrors() {
		// Texts to the person's phone when a session needs them and they're away (sky texts; off
		// unless they turned it on). One process on the Mac runs it: this one or `sky ws run`.
		textsOnce.Do(func() {
			ctl := control.New(p.a.eng, appVersion())
			go ctl.RunTexts(ctx, control.TextsOptions{By: "Lungo", Every: 5 * time.Second,
				Sessions: func(context.Context) ([]engine.Session, error) { return p.publishedSessions(), nil },
				Log: func(level, msg string) {
					if level != "info" {
						noteErr("texts: %s", msg)
					}
				}})
		})
	}
	r := &p.synced
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running == nil {
		r.running, r.failed = map[string]context.CancelFunc{}, map[string]string{}
	}
	want := map[string]engine.SyncedFolder{}
	if p.followsMirrors() {
		go p.a.openAtLoginByDefault() // so all this comes back after a restart (continuity.go)
		list, _ := engine.SyncedFolders()
		for _, f := range list {
			want[f.ID] = f
		}
	}
	for id, cancel := range r.running {
		if _, ok := want[id]; !ok {
			cancel()
			delete(r.running, id)
		}
	}
	// Images copied here paste into Claude on the machines folders are kept in sync with.
	var machines []string
	for _, f := range want {
		if !slices.Contains(machines, f.Machine) {
			machines = append(machines, f.Machine)
		}
	}
	slices.Sort(machines)
	if key := strings.Join(machines, ","); key != r.clipFor {
		if r.clipEnd != nil {
			r.clipEnd()
			r.clipEnd = nil
		}
		r.clipFor = key
		if len(machines) > 0 {
			c, cancel := context.WithCancel(ctx)
			r.clipEnd = cancel
			log := func(level, msg string) {
				if level == "warn" {
					noteErr("%s", msg)
				}
			}
			// The same link gives the agents there lungo-control, reaching every device from here.
			ctl := control.New(p.a.eng, appVersion())
			go p.a.eng.ShareClipboard(c, machines, engine.ClipOptions{Log: log, Link: func(ctx context.Context, r wsync.Endpoint, home, machine string) {
				if err := ctl.ServeMachine(ctx, r, home, machine, log); err != nil && ctx.Err() == nil {
					log("warn", "lungo-control for "+machine+": "+err.Error())
				}
			}})
		}
	}
	for id, f := range want {
		if r.running[id] != nil {
			continue
		}
		c, cancel := context.WithCancel(ctx)
		r.running[id] = cancel
		go func(f engine.SyncedFolder) {
			err := p.a.eng.KeepSynced(c, f, func(level, msg string) {
				if level != "step" {
					noteErr("sync %s ⇄ %s: %s", f.Local, f.Machine, msg)
				}
			})
			r.mu.Lock()
			if err != nil && r.failed[f.ID] != err.Error() {
				r.failed[f.ID] = err.Error()
				noteErr("sync %s ⇄ %s: %v", f.Local, f.Machine, err)
			}
			if r.running[f.ID] != nil {
				delete(r.running, f.ID) // the next tick tries again (another sky may hold it)
			}
			r.mu.Unlock()
			cancel()
		}(f)
	}
}

// SyncedFolders lists the folders kept in sync with a machine, with how each is doing.
func (a *App) SyncedFolders() []engine.SyncedStatus {
	list := engine.SyncStatuses()
	if list == nil {
		list = []engine.SyncedStatus{}
	}
	return list
}

// AddSyncedFolder keeps a folder here in sync with the same place on a machine, from now on.
func (a *App) AddSyncedFolder(machine, dir string) (engine.SyncedFolder, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	f, err := a.eng.AddSyncedFolder(ctx, machine, dir, "")
	if err != nil {
		return f, err
	}
	if a.poll != nil {
		go a.poll.keepSynced(a.ctx)
	}
	return f, nil
}

// RemoveSyncedFolder stops keeping a folder in sync; both copies stay as they are.
func (a *App) RemoveSyncedFolder(id string) error {
	engine.StopSynced(id)
	if err := engine.RemoveSyncedFolder(id); err != nil {
		return err
	}
	if a.poll != nil {
		go a.poll.keepSynced(a.ctx)
	}
	return nil
}
