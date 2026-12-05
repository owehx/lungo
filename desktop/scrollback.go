package main

import "context"

// PaneHistory is a session pane's recent history and screen, with colours, for scrolling it
// on this computer (see engine.PaneHistory).
func (a *App) PaneHistory(machine, session string, lines int) (string, error) {
	return a.eng.PaneHistory(context.Background(), machine, session, lines)
}
