package conflicts_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidemarq/tidemarq/internal/conflicts"
	"github.com/tidemarq/tidemarq/internal/db"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func pendingConflict(t *testing.T, svc *conflicts.Service, jobID int64, conflictPath string) *db.Conflict {
	t.Helper()
	st := conflicts.FileState{Exists: true, ContentHash: "x", ModTime: time.Now()}
	c, err := svc.Record(context.Background(), jobID, "file.txt", "ask-user", conflictPath, st, st)
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	return c
}

// Keep source / keep destination snapshot the side they overwrite, while it
// still holds its old content.
func TestResolve_SnapshotsOverwrittenSide(t *testing.T) {
	for _, tc := range []struct {
		action, overwritten, oldContent string
	}{
		{"keep-source", "dest", "dest version"},
		{"keep-dest", "src", "source version"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			d := newTestDB(t)
			svc := conflicts.New(d)
			dir := t.TempDir()
			srcPath := filepath.Join(dir, "src", "file.txt")
			destPath := filepath.Join(dir, "dest", "file.txt")
			writeTestFile(t, srcPath, "source version")
			writeTestFile(t, destPath, "dest version")
			c := pendingConflict(t, svc, seedJob(t, d), "")

			var snapped, snappedContent string
			sg := conflicts.Safeguards{Snapshot: func(p string) error {
				b, _ := os.ReadFile(p)
				snapped, snappedContent = p, string(b)
				return nil
			}}
			if err := svc.Resolve(context.Background(), c.ID, tc.action, srcPath, destPath, sg); err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			want := destPath
			if tc.overwritten == "src" {
				want = srcPath
			}
			if snapped != want || snappedContent != tc.oldContent {
				t.Errorf("snapshot got (%s, %q), want (%s, %q)", snapped, snappedContent, want, tc.oldContent)
			}
		})
	}
}

// If the snapshot fails, nothing is overwritten and the conflict stays pending.
func TestResolve_SnapshotFailureChangesNothing(t *testing.T) {
	d := newTestDB(t)
	svc := conflicts.New(d)
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src", "file.txt")
	destPath := filepath.Join(dir, "dest", "file.txt")
	writeTestFile(t, srcPath, "source version")
	writeTestFile(t, destPath, "dest version")
	c := pendingConflict(t, svc, seedJob(t, d), "")

	sg := conflicts.Safeguards{Snapshot: func(string) error { return errors.New("disk full") }}
	if err := svc.Resolve(context.Background(), c.ID, "keep-source", srcPath, destPath, sg); err == nil {
		t.Fatal("Resolve succeeded; want the snapshot error")
	}
	if b, _ := os.ReadFile(destPath); string(b) != "dest version" {
		t.Errorf("destination overwritten despite failed snapshot: %q", b)
	}
	got, err := svc.Get(context.Background(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "pending" {
		t.Errorf("status = %q, want pending", got.Status)
	}
}

// An old .conflict copy goes to quarantine on keep-source, and is never
// hard-deleted when no quarantine is available.
func TestResolve_KeepSource_QuarantinesOldConflictCopy(t *testing.T) {
	for _, withQuarantine := range []bool{true, false} {
		d := newTestDB(t)
		svc := conflicts.New(d)
		dir := t.TempDir()
		srcPath := filepath.Join(dir, "src", "file.txt")
		destPath := filepath.Join(dir, "dest", "file.txt")
		oldCopy := destPath + ".conflict.20260101T000000"
		writeTestFile(t, srcPath, "source version")
		writeTestFile(t, destPath, "source version")
		writeTestFile(t, oldCopy, "dest version")
		c := pendingConflict(t, svc, seedJob(t, d), oldCopy)

		var quarantined string
		sg := conflicts.Safeguards{}
		if withQuarantine {
			sg.Quarantine = func(p string) error { quarantined = p; return os.Remove(p) }
		}
		if err := svc.Resolve(context.Background(), c.ID, "keep-source", srcPath, destPath, sg); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		_, statErr := os.Stat(oldCopy)
		if withQuarantine && quarantined != oldCopy {
			t.Errorf("old copy not quarantined (got %q)", quarantined)
		}
		if !withQuarantine && statErr != nil {
			t.Errorf("old copy deleted with no quarantine available: %v", statErr)
		}
	}
}

// OnDetected fires once per new conflict, not on every run that sees it again.
func TestRecord_OnDetectedOncePerConflict(t *testing.T) {
	d := newTestDB(t)
	svc := conflicts.New(d)
	calls := 0
	svc.OnDetected(func(context.Context, *db.Conflict) { calls++ })
	jobID := seedJob(t, d)

	pendingConflict(t, svc, jobID, "")
	pendingConflict(t, svc, jobID, "")
	if calls != 1 {
		t.Errorf("OnDetected called %d times for one pending conflict, want 1", calls)
	}
}
