package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidemarq/tidemarq/internal/engine"
	"github.com/tidemarq/tidemarq/internal/versions"
)

func verifyCfg(cfg engine.Config, got map[string]string) engine.Config {
	cfg.VerifyDestination = true
	cfg.OnVerifyMismatch = func(rel, reason string) { got[rel] = reason }
	return cfg
}

// Damage that keeps size and mtime (bit rot, a tool that restores times) is
// invisible to a normal run; a verify run reads both sides, finds it, and
// restores the file from the source.
func TestEngine_Verify_RepairsSilentCorruption(t *testing.T) {
	eng, _, cfg, src, dst := destMetaEnv(t, "one-way-backup")
	writeWithMtime(t, filepath.Join(src, "film.mkv"), "frames", oldTime)
	writeWithMtime(t, filepath.Join(src, "ok.mkv"), "fine", oldTime)
	mustRun(t, eng, cfg)

	destFilm := filepath.Join(dst, "film.mkv")
	info, _ := os.Stat(destFilm)
	writeWithMtime(t, destFilm, "frXmes", info.ModTime())

	if res := mustRun(t, eng, cfg); res.FilesCopied != 0 {
		t.Fatalf("precondition: a normal run should not see this damage, copied=%d", res.FilesCopied)
	}

	got := map[string]string{}
	res := mustRun(t, eng, verifyCfg(cfg, got))
	if res.Mismatched != 1 || res.FilesCopied != 1 || res.FilesSkipped != 1 {
		t.Fatalf("verify: mismatched=%d copied=%d skipped=%d, want 1/1/1", res.Mismatched, res.FilesCopied, res.FilesSkipped)
	}
	if got["film.mkv"] != engine.MismatchContent || len(got) != 1 {
		t.Errorf("reported mismatches: %v", got)
	}
	if b, _ := os.ReadFile(destFilm); string(b) != "frames" {
		t.Errorf("dest after verify: %q", b)
	}

	// Idempotency: verifying again finds nothing and changes nothing.
	got = map[string]string{}
	res = mustRun(t, eng, verifyCfg(cfg, got))
	if res.Mismatched != 0 || res.FilesCopied != 0 || len(got) != 0 {
		t.Errorf("second verify: mismatched=%d copied=%d reported=%v", res.Mismatched, res.FilesCopied, got)
	}
}

// Adopted entries have no hash; a verify run fills it in.
func TestEngine_Verify_FillsMissingHashes(t *testing.T) {
	eng, d, cfg, src, dst := destMetaEnv(t, "one-way-backup")
	writeWithMtime(t, filepath.Join(src, "film.mkv"), "frames", oldTime)
	writeWithMtime(t, filepath.Join(dst, "film.mkv"), "frames", oldTime)
	mustRun(t, eng, cfg) // adopts without hashing

	countHashless := func() int {
		var n int
		if err := d.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM manifest_entries WHERE sha256 = ''`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if countHashless() != 1 {
		t.Fatal("precondition: adopted entry should have no hash")
	}
	res := mustRun(t, eng, verifyCfg(cfg, map[string]string{}))
	if res.FilesCopied != 0 || res.Mismatched != 0 {
		t.Fatalf("verify copied=%d mismatched=%d, want 0/0", res.FilesCopied, res.Mismatched)
	}
	if countHashless() != 0 {
		t.Error("verify should record the hash")
	}
}

// A destination copy that disappeared is reported as missing; a source file
// that was never synced is just copied, not reported.
func TestEngine_Verify_MissingAndNewFiles(t *testing.T) {
	eng, _, cfg, src, dst := destMetaEnv(t, "one-way-backup")
	writeWithMtime(t, filepath.Join(src, "gone.mkv"), "frames", oldTime)
	mustRun(t, eng, cfg)
	if err := os.Remove(filepath.Join(dst, "gone.mkv")); err != nil {
		t.Fatal(err)
	}
	writeWithMtime(t, filepath.Join(src, "new.mkv"), "brand new", oldTime)

	got := map[string]string{}
	res := mustRun(t, eng, verifyCfg(cfg, got))
	if res.FilesCopied != 2 || res.Mismatched != 1 {
		t.Fatalf("copied=%d mismatched=%d, want 2/1", res.FilesCopied, res.Mismatched)
	}
	if got["gone.mkv"] != engine.MismatchMissing || len(got) != 1 {
		t.Errorf("reported: %v", got)
	}
}

// Verify works against a network-mount mirror and still quarantines files
// that left the source, on the share.
func TestEngine_Verify_RemoteMirror(t *testing.T) {
	eng, cfg, src, shareDest, _ := remoteMirrorEnv(t, versions.LocationDestination)
	writeFile(t, filepath.Join(src, "keep.mkv"), "keep")
	writeFile(t, filepath.Join(src, "drop.mkv"), "drop")
	runOK(t, eng, cfg)
	if err := os.Remove(filepath.Join(src, "drop.mkv")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(shareDest, "keep.mkv"), "KEEP")

	got := map[string]string{}
	res := runOK(t, eng, verifyCfg(cfg, got))
	if res.Mismatched != 1 || res.Quarantined != 1 {
		t.Fatalf("mismatched=%d quarantined=%d, want 1/1", res.Mismatched, res.Quarantined)
	}
	if b, _ := os.ReadFile(filepath.Join(shareDest, "keep.mkv")); string(b) != "keep" {
		t.Errorf("keep.mkv on share: %q", b)
	}
}

func TestEngine_Verify_RefusesTwoWay(t *testing.T) {
	eng, jobID, src, dst, _, _ := testEnvFull(t)
	_, err := eng.Run(context.Background(), engine.Config{
		JobID: jobID, Mode: "two-way", SourcePath: src, DestinationPath: dst,
		VerifyDestination: true,
	})
	if !errors.Is(err, engine.ErrVerifyTwoWay) {
		t.Fatalf("want ErrVerifyTwoWay, got %v", err)
	}
}

// A verify run reads large files for minutes at a time, so it reports the
// file being checked while it reads, not only once the file is done. Both
// sides are read, each counting for half the file's share of the review.
func TestEngine_Verify_ReportsProgressWhileReading(t *testing.T) {
	for _, mode := range []string{"one-way-backup", "one-way-mirror"} {
		t.Run(mode, func(t *testing.T) {
			eng, _, cfg, src, _ := destMetaEnv(t, mode)
			const size = 256 * 1024
			writeWithMtime(t, filepath.Join(src, "film.mkv"), strings.Repeat("x", size), oldTime)
			mustRun(t, eng, cfg)

			var checking []engine.Progress
			vcfg := verifyCfg(cfg, map[string]string{})
			vcfg.OnProgress = func(p engine.Progress) {
				if p.FileAction == "checking" {
					checking = append(checking, p)
				}
			}
			mustRun(t, eng, vcfg)

			if len(checking) < 2 {
				t.Fatalf("got %d checking events, want one per side at least", len(checking))
			}
			var last int64
			sawDest := false
			for _, p := range checking {
				if p.CurrentFile != "film.mkv" || p.Phase != engine.PhaseComparing {
					t.Errorf("event %+v: want film.mkv in the comparing phase", p)
				}
				if p.BytesReviewed < last || p.BytesReviewed > size {
					t.Errorf("reviewed %d after %d: want non-decreasing and at most %d", p.BytesReviewed, last, size)
				}
				if p.BytesReviewed > size/2 {
					sawDest = true
				}
				last = p.BytesReviewed
			}
			if !sawDest {
				t.Error("no progress reported while reading the destination copy")
			}
		})
	}
}
