package db_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/tidemarq/tidemarq/internal/db"
)

func TestDeleteMount_RefusedWhileJobsUseIt(t *testing.T) {
	d := newJobTestDB(t)
	ctx := context.Background()

	m, err := d.CreateMount(ctx, db.CreateMountParams{Name: "nas", Type: "smb", Host: "h", Port: 445, SMBShare: "s"})
	if err != nil {
		t.Fatal(err)
	}
	src, err := d.CreateJob(ctx, db.CreateJobParams{Name: "from nas", SourcePath: "/a", DestinationPath: "/b", SourceMountID: &m.ID, Mode: "one-way-backup"})
	if err != nil {
		t.Fatal(err)
	}
	dst, err := d.CreateJob(ctx, db.CreateJobParams{Name: "a to nas", SourcePath: "/a", DestinationPath: "/b", DestMountID: &m.ID, Mode: "one-way-mirror"})
	if err != nil {
		t.Fatal(err)
	}

	var inUse *db.MountInUseError
	err = d.DeleteMount(ctx, m.ID)
	if !errors.As(err, &inUse) {
		t.Fatalf("DeleteMount with two jobs: got %v, want MountInUseError", err)
	}
	if want := []string{"a to nas", "from nas"}; !reflect.DeepEqual(inUse.JobNames, want) {
		t.Errorf("JobNames = %v, want %v", inUse.JobNames, want)
	}
	if _, err := d.GetMount(ctx, m.ID); err != nil {
		t.Fatalf("mount should still exist: %v", err)
	}

	// Once no job uses it, it can be deleted.
	if err := d.DeleteJob(ctx, src.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteJob(ctx, dst.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteMount(ctx, m.ID); err != nil {
		t.Fatalf("DeleteMount after jobs removed: %v", err)
	}
	if err := d.DeleteMount(ctx, m.ID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("deleting again: got %v, want ErrNotFound", err)
	}
}
