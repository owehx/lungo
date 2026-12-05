package main

import (
	"context"
	"time"

	"skybuild/internal/engine"
	"skybuild/internal/events"
)

// CopyPlanView is a machine copy's plan as the app shows it.
type CopyPlanView struct {
	Text     string   `json:"text"`
	Problems []string `json:"problems"`
	Commands []string `json:"commands"`
}

// CopyMachinePlan says what copying a machine would do. It changes nothing.
func (a *App) CopyMachinePlan(from, name, zone, size string) (CopyPlanView, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 2*time.Minute)
	defer cancel()
	p, err := a.eng.PlanCopy(ctx, engine.CopyOptions{From: from, Name: name, Zone: zone, Size: size})
	if err != nil {
		return CopyPlanView{}, err
	}
	return CopyPlanView{Text: engine.CopyPlanText(p), Problems: append([]string{}, p.Problems...), Commands: engine.CopyCommands(p)}, nil
}

// CopyMachine makes the copy. The app calls it only after the person read the plan and
// confirmed it; the plan is worked out again here and refused if anything now stands in the way.
func (a *App) CopyMachine(from, name, zone, size string) string {
	return a.ops.start("copy", "Copy "+from+" → "+name, name, func(ctx context.Context, r events.Reporter) (any, error) {
		p, err := a.eng.PlanCopy(ctx, engine.CopyOptions{From: from, Name: name, Zone: zone, Size: size})
		if err != nil {
			return nil, err
		}
		m, err := a.eng.Copy(ctx, p, r)
		a.emitMachines()
		if m == nil {
			return nil, err
		}
		return a.view(m), err
	})
}
