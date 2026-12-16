package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidemarq/tidemarq/internal/engine"
)

// A job's first run creates a missing destination folder, in every mode.
func TestEngine_FirstRunCreatesMissingDestination(t *testing.T) {
	for _, mode := range []string{"one-way-backup", "one-way-mirror", "two-way"} {
		t.Run(mode, func(t *testing.T) {
			eng, jobID, src, dst, vSvc, cSvc := testEnvFull(t)
			dst = filepath.Join(dst, "not", "yet", "created")
			writeFile(t, filepath.Join(src, "a.txt"), "a")

			cfg := engine.Config{
				JobID: jobID, Mode: mode, SourcePath: src, DestinationPath: dst,
				VersionsSvc: vSvc, ConflictsSvc: cSvc,
			}
			if _, err := eng.Run(context.Background(), cfg); err != nil {
				t.Fatalf("first Run: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dst, "a.txt")); err != nil {
				t.Fatalf("a.txt not copied to the new destination: %v", err)
			}

			// Idempotent second run.
			res, err := eng.Run(context.Background(), cfg)
			if err != nil {
				t.Fatalf("second Run: %v", err)
			}
			if res.FilesCopied != 0 {
				t.Errorf("second run copied %d files, want 0", res.FilesCopied)
			}
		})
	}
}

// Once a job has synced, a missing destination stops the run instead of
// recreating it (the drive or share is probably unmounted).
func TestEngine_MissingDestinationAfterSyncFails(t *testing.T) {
	for _, mode := range []string{"one-way-backup", "one-way-mirror", "two-way"} {
		t.Run(mode, func(t *testing.T) {
			eng, jobID, src, dst, vSvc, cSvc := testEnvFull(t)
			dst = filepath.Join(dst, "drive")
			writeFile(t, filepath.Join(src, "a.txt"), "a")

			cfg := engine.Config{
				JobID: jobID, Mode: mode, SourcePath: src, DestinationPath: dst,
				VersionsSvc: vSvc, ConflictsSvc: cSvc,
			}
			if _, err := eng.Run(context.Background(), cfg); err != nil {
				t.Fatalf("first Run: %v", err)
			}
			if err := os.RemoveAll(dst); err != nil {
				t.Fatal(err)
			}

			_, err := eng.Run(context.Background(), cfg)
			if !errors.Is(err, engine.ErrDestinationMissing) {
				t.Fatalf("Run with destination gone: got %v, want ErrDestinationMissing", err)
			}
			if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
				t.Errorf("destination was recreated; want it left absent")
			}
			// Two-way must not have propagated the "deletion" back to the source.
			if _, statErr := os.Stat(filepath.Join(src, "a.txt")); statErr != nil {
				t.Errorf("source file touched: %v", statErr)
			}
		})
	}
}
