package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"skybuild/internal/engine"
	"skybuild/internal/events"
	"skybuild/internal/model"
	"skybuild/internal/provider/gcp"
)

type fakeCopier struct {
	plan   *gcp.CopyPlan
	copied []*gcp.CopyPlan
}

func (f *fakeCopier) PlanCopy(_ context.Context, o engine.CopyOptions) (*gcp.CopyPlan, error) {
	return f.plan, nil
}

func (f *fakeCopier) Copy(_ context.Context, p *gcp.CopyPlan, _ events.Reporter) (*model.Machine, error) {
	f.copied = append(f.copied, p)
	return &model.Machine{Name: p.Name}, nil
}

func samplePlan() *gcp.CopyPlan {
	return &gcp.CopyPlan{From: "heaven", Project: "proj", FromZone: "us-east4-a", FromType: "e2-standard-16", FromStatus: "running",
		Name: "heaven-2", Zone: "us-east4-a", Region: "us-east4", Type: "e2-standard-16", User: "teddy", Tags: []string{"skybuild"},
		Method: gcp.CopyByClone, Disks: []gcp.CopyDisk{
			{Role: "boot", Source: "heaven", SizeGB: 30, Type: "pd-balanced", Target: "heaven-2"},
			{Role: "data", Source: "heaven-data", SizeGB: 1030, Type: "pd-balanced", Target: "heaven-2-data"},
		}, MinMinutes: 7, MaxMinutes: 20}
}

func direct(fn func(events.Reporter) error) error { return fn(events.Discard) }

// Without --yes, sky copy shows the plan and makes nothing.
func TestCopyNeedsYes(t *testing.T) {
	f := &fakeCopier{plan: samplePlan()}
	var out bytes.Buffer
	m, err := runCopy(context.Background(), f, engine.CopyOptions{From: "heaven", Name: "heaven-2"}, false, &out, direct)
	if err != nil || m != nil || len(f.copied) != 0 {
		t.Fatalf("without --yes: machine %v, err %v, copies %d", m, err, len(f.copied))
	}
	for _, want := range []string{"Copy heaven → heaven-2", "gcloud compute disks create heaven-2-data", "Nothing was created", "sky copy heaven heaven-2 --yes"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	m, err = runCopy(context.Background(), f, engine.CopyOptions{From: "heaven", Name: "heaven-2"}, true, &out, direct)
	if err != nil || m == nil || len(f.copied) != 1 || f.copied[0] != f.plan {
		t.Fatalf("with --yes: machine %v, err %v, copies %d", m, err, len(f.copied))
	}

	// A plan with problems is never carried out, --yes or not.
	f.plan.Problems = []string{"a VM named heaven-2 already exists in us-east4-a"}
	for _, yes := range []bool{false, true} {
		out.Reset()
		if _, err := runCopy(context.Background(), f, engine.CopyOptions{From: "heaven", Name: "heaven-2"}, yes, &out, direct); err == nil {
			t.Errorf("yes=%v: no error for a plan with problems", yes)
		}
	}
	if len(f.copied) != 1 {
		t.Errorf("copied %d times", len(f.copied))
	}
}
