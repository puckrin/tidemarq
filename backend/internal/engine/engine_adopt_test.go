package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidemarq/tidemarq/internal/engine"
	"github.com/tidemarq/tidemarq/internal/versions"
)

var adoptMtime = time.Date(2026, 5, 14, 16, 1, 48, 0, time.UTC)

// writeWithMtime writes content to p and sets its mtime.
func writeWithMtime(t *testing.T, p, content string, mtime time.Time) {
	t.Helper()
	writeFile(t, p, content)
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func mustRun(t *testing.T, eng *engine.Engine, cfg engine.Config) *engine.Result {
	t.Helper()
	res, err := eng.Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Errors) > 0 {
		t.Fatalf("file errors: %v", res.Errors)
	}
	return res
}

// A new job pointed at a destination that already holds identical copies
// (same size and mtime) must record them instead of re-copying.
func TestEngine_FirstRun_AdoptsMatchingDestinationFiles(t *testing.T) {
	for _, mode := range []string{"one-way-backup", "one-way-mirror"} {
		t.Run(mode, func(t *testing.T) {
			eng, jobID, src, dst := testEnv(t)
			for _, rel := range []string{"a.mkv", filepath.Join("sub", "b.mkv")} {
				writeWithMtime(t, filepath.Join(src, rel), "film bytes "+rel, adoptMtime)
				writeWithMtime(t, filepath.Join(dst, rel), "film bytes "+rel, adoptMtime)
			}
			cfg := engine.Config{JobID: jobID, Mode: mode, SourcePath: src, DestinationPath: dst}

			res := mustRun(t, eng, cfg)
			if res.FilesCopied != 0 || res.BytesCopied != 0 || res.FilesSkipped != 2 {
				t.Errorf("first run: copied=%d bytes=%d skipped=%d, want 0/0/2", res.FilesCopied, res.BytesCopied, res.FilesSkipped)
			}
			res = mustRun(t, eng, cfg)
			if res.FilesCopied != 0 || res.FilesSkipped != 2 {
				t.Errorf("second run: copied=%d skipped=%d, want 0/2", res.FilesCopied, res.FilesSkipped)
			}
		})
	}
}

// Adoption needs both size and mtime to match; anything else is copied.
func TestEngine_FirstRun_CopiesWhenDestinationDiffers(t *testing.T) {
	eng, jobID, src, dst := testEnv(t)
	writeWithMtime(t, filepath.Join(src, "size.txt"), "source version", adoptMtime)
	writeWithMtime(t, filepath.Join(dst, "size.txt"), "older", adoptMtime)
	writeWithMtime(t, filepath.Join(src, "mtime.txt"), "same length!", adoptMtime)
	writeWithMtime(t, filepath.Join(dst, "mtime.txt"), "same length?", adoptMtime.Add(-time.Hour))
	writeWithMtime(t, filepath.Join(src, "new.txt"), "only on source", adoptMtime)

	res := mustRun(t, eng, engine.Config{JobID: jobID, SourcePath: src, DestinationPath: dst})
	if res.FilesCopied != 3 {
		t.Errorf("copied=%d, want 3", res.FilesCopied)
	}
	for rel, want := range map[string]string{"size.txt": "source version", "mtime.txt": "same length!", "new.txt": "only on source"} {
		if got, _ := os.ReadFile(filepath.Join(dst, rel)); string(got) != want {
			t.Errorf("%s: got %q, want %q", rel, got, want)
		}
	}
}

// With FullChecksum, matching size and mtime are not enough: content must hash equal.
func TestEngine_FirstRun_FullChecksumComparesContent(t *testing.T) {
	eng, jobID, src, dst := testEnv(t)
	writeWithMtime(t, filepath.Join(src, "same.bin"), "identical", adoptMtime)
	writeWithMtime(t, filepath.Join(dst, "same.bin"), "identical", adoptMtime)
	writeWithMtime(t, filepath.Join(src, "diff.bin"), "content A", adoptMtime)
	writeWithMtime(t, filepath.Join(dst, "diff.bin"), "content B", adoptMtime)
	cfg := engine.Config{JobID: jobID, SourcePath: src, DestinationPath: dst, FullChecksum: true}

	res := mustRun(t, eng, cfg)
	if res.FilesCopied != 1 || res.FilesSkipped != 1 {
		t.Errorf("first run: copied=%d skipped=%d, want 1/1", res.FilesCopied, res.FilesSkipped)
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "diff.bin")); string(got) != "content A" {
		t.Errorf("diff.bin: got %q, want source content", got)
	}
	res = mustRun(t, eng, cfg)
	if res.FilesCopied != 0 {
		t.Errorf("second run copied %d, want 0", res.FilesCopied)
	}
}

// The user's scenario: local source mirrored to a network mount that already
// has the files. Nothing is copied; a later source delete still quarantines.
func TestEngine_FirstRun_AdoptsOnRemoteMirrorThenQuarantines(t *testing.T) {
	eng, cfg, src, shareDest, _ := remoteMirrorEnv(t, versions.LocationDestination)
	for _, rel := range []string{"keep.mkv", "gone.mkv"} {
		writeWithMtime(t, filepath.Join(src, rel), "film "+rel, adoptMtime)
		writeWithMtime(t, filepath.Join(shareDest, rel), "film "+rel, adoptMtime)
	}

	res := mustRun(t, eng, cfg)
	if res.FilesCopied != 0 || res.FilesSkipped != 2 {
		t.Fatalf("first run: copied=%d skipped=%d, want 0/2", res.FilesCopied, res.FilesSkipped)
	}
	if err := os.Remove(filepath.Join(src, "gone.mkv")); err != nil {
		t.Fatal(err)
	}
	res = mustRun(t, eng, cfg)
	if res.Quarantined != 1 || res.FilesCopied != 0 {
		t.Errorf("second run: quarantined=%d copied=%d, want 1/0", res.Quarantined, res.FilesCopied)
	}
	if got := quarantinedCopies(t, filepath.Join(shareDest, ".tidemarq-quarantine")); len(got) != 1 {
		t.Errorf("expected gone.mkv in share quarantine, got %v", got)
	}
}

// Entries adopted without a hash must still let two-way sync tell which side
// changed: a source-only edit after adoption is a normal copy, not a conflict.
func TestEngine_AdoptedEntries_TwoWayKnowsWhichSideChanged(t *testing.T) {
	eng, jobID, src, dst, vSvc, cSvc := testEnvFull(t)
	writeWithMtime(t, filepath.Join(src, "doc.txt"), "shared", adoptMtime)
	writeWithMtime(t, filepath.Join(dst, "doc.txt"), "shared", adoptMtime)

	// Adopt via a one-way run (no copy, hashless manifest entry).
	res := mustRun(t, eng, engine.Config{JobID: jobID, SourcePath: src, DestinationPath: dst})
	if res.FilesCopied != 0 {
		t.Fatalf("adoption run copied %d, want 0", res.FilesCopied)
	}

	// Edit only the source, then sync two-way.
	writeWithMtime(t, filepath.Join(src, "doc.txt"), "edited on source", adoptMtime.Add(time.Hour))
	res = mustRun(t, eng, engine.Config{JobID: jobID, Mode: "two-way", SourcePath: src, DestinationPath: dst,
		VersionsSvc: vSvc, ConflictsSvc: cSvc})
	if res.Conflicts != 0 || res.FilesCopied != 1 {
		t.Errorf("two-way after adoption: conflicts=%d copied=%d, want 0/1", res.Conflicts, res.FilesCopied)
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "doc.txt")); string(got) != "edited on source" {
		t.Errorf("dest: got %q, want source edit", got)
	}
}
