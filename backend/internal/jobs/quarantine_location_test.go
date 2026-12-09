package jobs_test

import (
	"context"
	"testing"

	"github.com/tidemarq/tidemarq/internal/jobs"
)

func TestCreate_QuarantineLocation_DefaultsToDestination(t *testing.T) {
	svc, src, dst := newTestService(t)
	j, err := svc.Create(context.Background(), jobs.CreateParams{
		Name: "q-default", SourcePath: src, DestinationPath: dst, Mode: "one-way-mirror",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if j.QuarantineLocation != "destination" {
		t.Errorf("QuarantineLocation: got %q, want destination", j.QuarantineLocation)
	}
}

func TestCreateUpdate_QuarantineLocation_RoundTripsAndValidates(t *testing.T) {
	svc, src, dst := newTestService(t)
	ctx := context.Background()

	j, err := svc.Create(ctx, jobs.CreateParams{
		Name: "q-local", SourcePath: src, DestinationPath: dst, Mode: "one-way-mirror",
		QuarantineLocation: "local",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got, _ := svc.Get(ctx, j.ID); got.QuarantineLocation != "local" {
		t.Errorf("persisted QuarantineLocation: got %q, want local", got.QuarantineLocation)
	}

	if _, err := svc.Create(ctx, jobs.CreateParams{
		Name: "q-bad", SourcePath: src, DestinationPath: dst, Mode: "one-way-mirror",
		QuarantineLocation: "cloud",
	}); err == nil {
		t.Error("Create should reject an unknown quarantine_location")
	}
	if _, err := svc.Update(ctx, j.ID, jobs.UpdateParams{
		Name: "q-local", SourcePath: src, DestinationPath: dst, Mode: "one-way-mirror",
		QuarantineLocation: "cloud",
	}); err == nil {
		t.Error("Update should reject an unknown quarantine_location")
	}
}
