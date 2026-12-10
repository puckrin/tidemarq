package versions_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidemarq/tidemarq/internal/db"
	"github.com/tidemarq/tidemarq/internal/mountfs"
	"github.com/tidemarq/tidemarq/internal/mounts"
	"github.com/tidemarq/tidemarq/internal/versions"
)

const mountID int64 = 3

// remoteFS hides LocalFS behind the MountFS interface.
type remoteFS struct{ mountfs.MountFS }

// fakeMounts serves mount mountID from base; other IDs are "deleted".
// When down is set, every open fails as an unreachable share would.
type fakeMounts struct {
	base string
	down bool
}

func (f *fakeMounts) OpenAt(_ context.Context, id int64, root string) (mountfs.MountFS, error) {
	if f.down {
		return nil, errors.New("dial tcp: connection refused")
	}
	if id != mountID {
		return nil, mounts.ErrNotFound
	}
	return remoteFS{mountfs.NewLocalFS(filepath.Join(f.base, filepath.FromSlash(root)))}, nil
}

type remoteEnv struct {
	svc    *versions.Service
	db     *db.DB
	jobID  int64
	share  string // mount base on disk
	dest   string // job destination on disk: <share>/docs
	localQ string
	mounts *fakeMounts
}

func newRemoteEnv(t *testing.T) *remoteEnv {
	t.Helper()
	svc, d, jobID := newTestService(t)
	env := &remoteEnv{svc: svc, db: d, jobID: jobID, share: t.TempDir(), localQ: t.TempDir()}
	env.dest = filepath.Join(env.share, "docs")
	env.mounts = &fakeMounts{base: env.share}
	svc.ConfigureMounts(env.mounts, env.localQ)
	return env
}

func (e *remoteEnv) destination() versions.Destination {
	id := mountID
	return versions.Destination{Path: "docs", MountID: &id}
}

func (e *remoteEnv) quarantine(t *testing.T, rel, content, location string) *db.QuarantineEntry {
	t.Helper()
	writeFile(t, filepath.Join(e.dest, filepath.FromSlash(rel)), content)
	entry, err := e.svc.QuarantineFS(context.Background(), versions.FSQuarantineParams{
		JobID: e.jobID, RelPath: rel,
		DestFS:      remoteFS{mountfs.NewLocalFS(e.dest)},
		DestMountID: mountID, DestRoot: "docs",
		Location: location, Algo: "blake3",
	})
	if err != nil {
		t.Fatalf("QuarantineFS: %v", err)
	}
	if entry == nil {
		t.Fatal("QuarantineFS returned no entry")
	}
	return entry
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("reading %s: %v", p, err)
	}
	return string(b)
}

func assertGone(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("%s should not exist (err=%v)", p, err)
	}
}

func TestQuarantineFS_Destination_RecordsMountAndPath(t *testing.T) {
	env := newRemoteEnv(t)
	e := env.quarantine(t, "a/report.pdf", "pdf bytes", versions.LocationDestination)

	if e.QuarantineMountID == nil || *e.QuarantineMountID != mountID || e.QuarantineRoot != "docs" {
		t.Fatalf("entry should record mount %d at root docs, got mount=%v root=%q", mountID, e.QuarantineMountID, e.QuarantineRoot)
	}
	// No known hash was passed, and on-share quarantine never reads the file
	// to compute one, so the hash is left empty; the size is still recorded.
	if e.ContentHash != "" || e.SizeBytes != int64(len("pdf bytes")) {
		t.Errorf("want empty hash and size 9: hash=%q size=%d", e.ContentHash, e.SizeBytes)
	}
	assertGone(t, filepath.Join(env.dest, "a", "report.pdf"))
	if got := readFile(t, filepath.Join(env.dest, filepath.FromSlash(e.QuarantinePath))); got != "pdf bytes" {
		t.Errorf("quarantined content: %q", got)
	}
}

// unreadableFS fails every Open, as a share that drops long reads would.
type unreadableFS struct{ mountfs.MountFS }

func (unreadableFS) Open(string) (io.ReadCloser, error) {
	return nil, errors.New("read: connection reset by peer")
}

// On-share quarantine is a rename on the mount, so it must not read the file:
// a large file that cannot be read still quarantines, and a known manifest
// hash is recorded as-is.
func TestQuarantineFS_Destination_NeverReadsFile(t *testing.T) {
	env := newRemoteEnv(t)
	writeFile(t, filepath.Join(env.dest, "film.mkv"), "lots of bytes")
	entry, err := env.svc.QuarantineFS(context.Background(), versions.FSQuarantineParams{
		JobID: env.jobID, RelPath: "film.mkv",
		DestFS:      unreadableFS{mountfs.NewLocalFS(env.dest)},
		DestMountID: mountID, DestRoot: "docs",
		Location: versions.LocationDestination, Algo: "blake3",
		KnownHash: "abc123",
	})
	if err != nil {
		t.Fatalf("QuarantineFS should not read the file: %v", err)
	}
	if entry == nil || entry.ContentHash != "abc123" {
		t.Fatalf("want known hash recorded, got %+v", entry)
	}
	assertGone(t, filepath.Join(env.dest, "film.mkv"))
}

func TestQuarantineFS_AlreadyGone_ReturnsNil(t *testing.T) {
	env := newRemoteEnv(t)
	if err := os.MkdirAll(env.dest, 0o755); err != nil {
		t.Fatal(err)
	}
	e, err := env.svc.QuarantineFS(context.Background(), versions.FSQuarantineParams{
		JobID: env.jobID, RelPath: "missing.txt",
		DestFS: remoteFS{mountfs.NewLocalFS(env.dest)}, DestMountID: mountID, DestRoot: "docs",
		Location: versions.LocationDestination, Algo: "blake3",
	})
	if err != nil || e != nil {
		t.Fatalf("got entry=%v err=%v, want nil/nil", e, err)
	}
}

func TestRestoreQuarantineTo_SameMount_RenamesBack(t *testing.T) {
	env := newRemoteEnv(t)
	e := env.quarantine(t, "a/report.pdf", "pdf bytes", versions.LocationDestination)

	if err := env.svc.RestoreQuarantineTo(context.Background(), e.ID, env.destination()); err != nil {
		t.Fatalf("RestoreQuarantineTo: %v", err)
	}
	if got := readFile(t, filepath.Join(env.dest, "a", "report.pdf")); got != "pdf bytes" {
		t.Errorf("restored content: %q", got)
	}
	assertGone(t, filepath.Join(env.dest, ".tidemarq-quarantine"))
	got, _ := env.svc.GetQuarantineEntry(context.Background(), e.ID)
	if got.Status != "restored" {
		t.Errorf("status: got %q, want restored", got.Status)
	}
}

func TestRestoreQuarantineTo_RefusesToOverwrite(t *testing.T) {
	env := newRemoteEnv(t)
	e := env.quarantine(t, "notes.txt", "old", versions.LocationDestination)
	writeFile(t, filepath.Join(env.dest, "notes.txt"), "new file since")

	err := env.svc.RestoreQuarantineTo(context.Background(), e.ID, env.destination())
	if !errors.Is(err, versions.ErrRestoreTargetExists) {
		t.Fatalf("got %v, want ErrRestoreTargetExists", err)
	}
	if got := readFile(t, filepath.Join(env.dest, "notes.txt")); got != "new file since" {
		t.Errorf("existing file was modified: %q", got)
	}
	if got := readFile(t, filepath.Join(env.dest, filepath.FromSlash(e.QuarantinePath))); got != "old" {
		t.Errorf("quarantined copy was disturbed: %q", got)
	}
}

func TestQuarantineFS_Local_StoresOnServerAndRestoresToMount(t *testing.T) {
	env := newRemoteEnv(t)
	e := env.quarantine(t, "a/sheet.xlsx", "cells", versions.LocationLocal)

	if e.QuarantineMountID != nil {
		t.Fatalf("local-store entry should have no mount, got %v", *e.QuarantineMountID)
	}
	if rel, err := filepath.Rel(env.localQ, e.QuarantinePath); err != nil || !filepath.IsLocal(rel) {
		t.Fatalf("quarantine path %q should be under %q", e.QuarantinePath, env.localQ)
	}
	assertGone(t, filepath.Join(env.dest, "a", "sheet.xlsx"))
	assertGone(t, filepath.Join(env.dest, ".tidemarq-quarantine"))
	if got := readFile(t, e.QuarantinePath); got != "cells" {
		t.Errorf("local quarantined content: %q", got)
	}

	if err := env.svc.RestoreQuarantineTo(context.Background(), e.ID, env.destination()); err != nil {
		t.Fatalf("RestoreQuarantineTo: %v", err)
	}
	if got := readFile(t, filepath.Join(env.dest, "a", "sheet.xlsx")); got != "cells" {
		t.Errorf("restored content: %q", got)
	}
	assertGone(t, e.QuarantinePath)
	assertGone(t, filepath.Join(env.localQ, "1"))
}

func TestDeleteQuarantineFrom_Mount(t *testing.T) {
	env := newRemoteEnv(t)
	e := env.quarantine(t, "x.bin", "x", versions.LocationDestination)

	if err := env.svc.DeleteQuarantineFrom(context.Background(), e.ID, env.destination()); err != nil {
		t.Fatalf("DeleteQuarantineFrom: %v", err)
	}
	assertGone(t, filepath.Join(env.dest, ".tidemarq-quarantine"))
	got, _ := env.svc.GetQuarantineEntry(context.Background(), e.ID)
	if got.Status != "deleted" {
		t.Errorf("status: got %q, want deleted", got.Status)
	}
}

// expireAll backdates every active entry so the next sweep treats it as expired.
func expireAll(t *testing.T, d *db.DB) {
	t.Helper()
	if _, err := d.ExecContext(context.Background(),
		`UPDATE quarantine_entries SET expires_at = ? WHERE status = 'active'`,
		time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
}

func TestExpireQuarantine_Mount_RetriesWhenUnreachable(t *testing.T) {
	env := newRemoteEnv(t)
	e := env.quarantine(t, "old.log", "log", versions.LocationDestination)
	stored := filepath.Join(env.dest, filepath.FromSlash(e.QuarantinePath))
	expireAll(t, env.db)

	// Share offline: the record must survive so the file is not orphaned.
	env.mounts.down = true
	if err := env.svc.ExpireQuarantine(context.Background()); err != nil {
		t.Fatalf("ExpireQuarantine (down): %v", err)
	}
	if _, err := env.svc.GetQuarantineEntry(context.Background(), e.ID); err != nil {
		t.Fatalf("entry should be kept while the mount is unreachable: %v", err)
	}
	if got := readFile(t, stored); got != "log" {
		t.Errorf("file should be untouched while offline: %q", got)
	}

	// Share back: file and record both go.
	env.mounts.down = false
	if err := env.svc.ExpireQuarantine(context.Background()); err != nil {
		t.Fatalf("ExpireQuarantine (up): %v", err)
	}
	assertGone(t, stored)
	if _, err := env.svc.GetQuarantineEntry(context.Background(), e.ID); !errors.Is(err, versions.ErrNotFound) {
		t.Errorf("entry should be removed after expiry, got %v", err)
	}
}

func TestExpireQuarantine_DeletedMount_DropsRecord(t *testing.T) {
	env := newRemoteEnv(t)
	e := env.quarantine(t, "orphan.txt", "o", versions.LocationDestination)
	if _, err := env.db.ExecContext(context.Background(),
		`UPDATE quarantine_entries SET quarantine_mount_id = 999 WHERE id = ?`, e.ID); err != nil {
		t.Fatal(err)
	}
	expireAll(t, env.db)

	if err := env.svc.ExpireQuarantine(context.Background()); err != nil {
		t.Fatalf("ExpireQuarantine: %v", err)
	}
	if _, err := env.svc.GetQuarantineEntry(context.Background(), e.ID); !errors.Is(err, versions.ErrNotFound) {
		t.Errorf("record for a deleted mount should be dropped, got %v", err)
	}
}
