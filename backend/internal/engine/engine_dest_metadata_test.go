package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidemarq/tidemarq/internal/db"
	"github.com/tidemarq/tidemarq/internal/engine"
	"github.com/tidemarq/tidemarq/internal/manifest"
	"github.com/tidemarq/tidemarq/internal/mountfs"
	"github.com/tidemarq/tidemarq/migrations"
)

// timedRemoteFS is a fake network mount that, like SMBFS and SFTPFS, can set
// modification times. remoteFS (embedding only the MountFS interface) cannot,
// which stands in for a share that refuses mtime changes.
type timedRemoteFS struct {
	mountfs.MountFS
	local *mountfs.LocalFS
}

func newTimedRemoteFS(root string) timedRemoteFS {
	l := mountfs.NewLocalFS(root)
	return timedRemoteFS{MountFS: l, local: l}
}

func (r timedRemoteFS) Chtimes(relPath string, mtime time.Time) error {
	return r.local.Chtimes(relPath, mtime)
}

// destMetaEnv is a one-way job with direct DB access, so tests can inspect
// and age manifest rows.
func destMetaEnv(t *testing.T, mode string) (eng *engine.Engine, d *db.DB, cfg engine.Config, src, dst string) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.Migrate(migrations.FS); err != nil {
		t.Fatal(err)
	}
	src, dst = t.TempDir(), t.TempDir()
	job, err := d.CreateJob(context.Background(), db.CreateJobParams{
		Name: "meta", SourcePath: src, DestinationPath: dst, Mode: mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	eng = engine.New(manifest.New(d))
	cfg = engine.Config{JobID: job.ID, Mode: mode, SourcePath: src, DestinationPath: dst}
	return eng, d, cfg, src, dst
}

var oldTime = time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)

// Copies to a network mount get the source's mtime, like local copies do.
func TestEngine_RemoteCopy_PreservesSourceMtime(t *testing.T) {
	eng, _, cfg, src, dst := destMetaEnv(t, "one-way-backup")
	cfg.DestFS = newTimedRemoteFS(dst)
	writeWithMtime(t, filepath.Join(src, "a", "film.mkv"), "frames", oldTime)

	mustRun(t, eng, cfg)

	info, err := os.Stat(filepath.Join(dst, "a", "film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Errorf("dest mtime: got %v, want source mtime %v", info.ModTime(), oldTime)
	}
}

// A share that ignores mtime changes keeps the copy time; the engine records
// what is actually there, so the next run still skips.
func TestEngine_RemoteCopy_IdempotentWhenShareKeepsCopyTime(t *testing.T) {
	eng, _, cfg, src, dst := destMetaEnv(t, "one-way-mirror")
	cfg.DestFS = remoteFS{mountfs.NewLocalFS(dst)}
	cfg.DestMountID = testMountID
	writeWithMtime(t, filepath.Join(src, "film.mkv"), "frames", oldTime)

	mustRun(t, eng, cfg)
	res := mustRun(t, eng, cfg)
	if res.FilesCopied != 0 || res.FilesSkipped != 1 {
		t.Errorf("second run: copied=%d skipped=%d, want 0/1", res.FilesCopied, res.FilesSkipped)
	}
}

// A destination file edited or damaged after the sync is noticed from its
// size or mtime alone and restored from the source on the next run.
func TestEngine_DetectsChangedDestinationFile(t *testing.T) {
	cases := []struct {
		name   string
		remote bool
		damage func(t *testing.T, p string)
	}{
		{"local same size new mtime", false, func(t *testing.T, p string) {
			writeWithMtime(t, p, "XXXXXX", time.Now().Add(-time.Hour))
		}},
		{"local truncated", false, func(t *testing.T, p string) {
			if err := os.Truncate(p, 2); err != nil {
				t.Fatal(err)
			}
		}},
		{"remote same size new mtime", true, func(t *testing.T, p string) {
			writeWithMtime(t, p, "XXXXXX", time.Now().Add(-time.Hour))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, cfg, src, dst := destMetaEnv(t, "one-way-backup")
			if tc.remote {
				cfg.DestFS = newTimedRemoteFS(dst)
			}
			writeWithMtime(t, filepath.Join(src, "film.mkv"), "frames", oldTime)
			mustRun(t, eng, cfg)

			tc.damage(t, filepath.Join(dst, "film.mkv"))

			res := mustRun(t, eng, cfg)
			if res.FilesCopied != 1 {
				t.Fatalf("damaged dest: copied=%d, want 1", res.FilesCopied)
			}
			if got, _ := os.ReadFile(filepath.Join(dst, "film.mkv")); string(got) != "frames" {
				t.Errorf("dest content after repair: %q", got)
			}
			// Idempotency: once repaired, nothing more happens.
			res = mustRun(t, eng, cfg)
			if res.FilesCopied != 0 {
				t.Errorf("run after repair copied %d, want 0", res.FilesCopied)
			}
		})
	}
}

// Rows written before dest_mod_time existed are backfilled from the current
// destination file instead of triggering a re-copy, and later changes to that
// file are then detected.
func TestEngine_LegacyEntry_BackfillsDestMtime(t *testing.T) {
	eng, d, cfg, src, dst := destMetaEnv(t, "one-way-backup")
	writeWithMtime(t, filepath.Join(src, "film.mkv"), "frames", oldTime)
	mustRun(t, eng, cfg)

	if _, err := d.ExecContext(context.Background(), `UPDATE manifest_entries SET dest_mod_time = NULL`); err != nil {
		t.Fatal(err)
	}
	res := mustRun(t, eng, cfg)
	if res.FilesCopied != 0 || res.FilesSkipped != 1 {
		t.Fatalf("legacy entry: copied=%d skipped=%d, want 0/1", res.FilesCopied, res.FilesSkipped)
	}
	var n int
	if err := d.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM manifest_entries WHERE dest_mod_time IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("dest_mod_time not backfilled")
	}

	writeWithMtime(t, filepath.Join(dst, "film.mkv"), "XXXXXX", time.Now().Add(-time.Hour))
	if res := mustRun(t, eng, cfg); res.FilesCopied != 1 {
		t.Errorf("change after backfill: copied=%d, want 1", res.FilesCopied)
	}
}

// Adoption records the destination's mtime too, so an adopted file that is
// later changed on the destination is restored.
func TestEngine_AdoptedEntry_DetectsLaterDestinationChange(t *testing.T) {
	eng, _, cfg, src, dst := destMetaEnv(t, "one-way-backup")
	writeWithMtime(t, filepath.Join(src, "film.mkv"), "frames", oldTime)
	writeWithMtime(t, filepath.Join(dst, "film.mkv"), "frames", oldTime)

	if res := mustRun(t, eng, cfg); res.FilesCopied != 0 {
		t.Fatalf("adoption run copied %d", res.FilesCopied)
	}
	writeWithMtime(t, filepath.Join(dst, "film.mkv"), "XXXXXX", time.Now().Add(-time.Hour))
	if res := mustRun(t, eng, cfg); res.FilesCopied != 1 {
		t.Errorf("change after adoption: copied=%d, want 1", res.FilesCopied)
	}
}
