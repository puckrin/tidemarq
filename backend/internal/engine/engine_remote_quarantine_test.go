package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidemarq/tidemarq/internal/engine"
	"github.com/tidemarq/tidemarq/internal/mountfs"
	"github.com/tidemarq/tidemarq/internal/versions"
)

// remoteFS wraps a LocalFS so the engine treats it as a network mount: it is
// not a *mountfs.LocalFS, so every operation goes through the MountFS API.
type remoteFS struct{ mountfs.MountFS }

// fakeMounts opens remoteFS instances under base, standing in for
// mounts.Service so restore/expiry can reach the "share".
type fakeMounts struct{ base string }

func (f fakeMounts) OpenAt(_ context.Context, _ int64, root string) (mountfs.MountFS, error) {
	return remoteFS{mountfs.NewLocalFS(filepath.Join(f.base, filepath.FromSlash(root)))}, nil
}

const testMountID = 7

// remoteMirrorEnv returns a mirror config whose destination is a fake network
// mount at <share>/films, plus the share's on-disk path and the local
// quarantine dir.
func remoteMirrorEnv(t *testing.T, location string) (eng *engine.Engine, cfg engine.Config, src, shareDest, localQ string) {
	t.Helper()
	eng, jobID, src, _, vSvc, _ := testEnvFull(t)
	share := t.TempDir()
	localQ = t.TempDir()
	vSvc.ConfigureMounts(fakeMounts{base: share}, localQ)

	shareDest = filepath.Join(share, "films")
	if err := os.MkdirAll(shareDest, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg = engine.Config{
		JobID: jobID, Mode: "one-way-mirror",
		SourcePath: src, DestinationPath: "films",
		DestFS:             remoteFS{mountfs.NewLocalFS(shareDest)},
		DestMountID:        testMountID,
		QuarantineLocation: location,
		VersionsSvc:        vSvc,
	}
	return eng, cfg, src, shareDest, localQ
}

func runOK(t *testing.T, eng *engine.Engine, cfg engine.Config) *engine.Result {
	t.Helper()
	res, err := eng.Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Errors) > 0 {
		t.Fatalf("Run reported file errors: %v", res.Errors)
	}
	return res
}

// quarantinedCopies returns every file under dir (recursively).
func quarantinedCopies(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestEngine_MirrorRemote_QuarantinesOnDestination(t *testing.T) {
	eng, cfg, src, shareDest, localQ := remoteMirrorEnv(t, versions.LocationDestination)
	writeFile(t, filepath.Join(src, "keep.txt"), "keep")
	writeFile(t, filepath.Join(src, "sub", "gone.txt"), "gone")

	runOK(t, eng, cfg)
	if err := os.Remove(filepath.Join(src, "sub", "gone.txt")); err != nil {
		t.Fatal(err)
	}

	res := runOK(t, eng, cfg)
	if res.Quarantined != 1 {
		t.Fatalf("Quarantined: got %d, want 1", res.Quarantined)
	}
	if _, err := os.Stat(filepath.Join(shareDest, "sub", "gone.txt")); !os.IsNotExist(err) {
		t.Error("gone.txt should have left its original location on the share")
	}
	if _, err := os.Stat(filepath.Join(shareDest, "sub")); !os.IsNotExist(err) {
		t.Error("empty sub/ should have been pruned on the share")
	}
	copies := quarantinedCopies(t, filepath.Join(shareDest, ".tidemarq-quarantine"))
	if len(copies) != 1 || !strings.Contains(filepath.ToSlash(copies[0]), ".tidemarq-quarantine/sub/gone.txt/") {
		t.Fatalf("expected one quarantined copy of sub/gone.txt on the share, got %v", copies)
	}
	if data, _ := os.ReadFile(copies[0]); string(data) != "gone" {
		t.Errorf("quarantined content: got %q", data)
	}
	if got := quarantinedCopies(t, localQ); len(got) != 0 {
		t.Errorf("local quarantine should be empty, got %v", got)
	}

	// Idempotency: a further run with no changes mutates nothing.
	res = runOK(t, eng, cfg)
	if res.FilesCopied != 0 || res.Quarantined != 0 {
		t.Errorf("third run: copied=%d quarantined=%d, want 0/0", res.FilesCopied, res.Quarantined)
	}
	if got := quarantinedCopies(t, filepath.Join(shareDest, ".tidemarq-quarantine")); len(got) != 1 {
		t.Errorf("quarantine changed on idempotent run: %v", got)
	}
}

func TestEngine_MirrorRemote_QuarantinesLocally(t *testing.T) {
	eng, cfg, src, shareDest, localQ := remoteMirrorEnv(t, versions.LocationLocal)
	writeFile(t, filepath.Join(src, "keep.txt"), "keep")
	writeFile(t, filepath.Join(src, "gone.txt"), "gone")

	runOK(t, eng, cfg)
	if err := os.Remove(filepath.Join(src, "gone.txt")); err != nil {
		t.Fatal(err)
	}

	res := runOK(t, eng, cfg)
	if res.Quarantined != 1 {
		t.Fatalf("Quarantined: got %d, want 1", res.Quarantined)
	}
	if _, err := os.Stat(filepath.Join(shareDest, "gone.txt")); !os.IsNotExist(err) {
		t.Error("gone.txt should have been removed from the share")
	}
	if _, err := os.Stat(filepath.Join(shareDest, ".tidemarq-quarantine")); !os.IsNotExist(err) {
		t.Error("no quarantine folder should be created on the share in local mode")
	}
	copies := quarantinedCopies(t, localQ)
	if len(copies) != 1 {
		t.Fatalf("expected one copy in local quarantine, got %v", copies)
	}
	if data, _ := os.ReadFile(copies[0]); string(data) != "gone" {
		t.Errorf("local quarantined content: got %q", data)
	}

	res = runOK(t, eng, cfg)
	if res.FilesCopied != 0 || res.Quarantined != 0 {
		t.Errorf("third run: copied=%d quarantined=%d, want 0/0", res.FilesCopied, res.Quarantined)
	}
}

func TestEngine_MirrorRemote_RequiresMountID(t *testing.T) {
	eng, cfg, src, shareDest, _ := remoteMirrorEnv(t, versions.LocationDestination)
	writeFile(t, filepath.Join(src, "a.txt"), "a")
	cfg.DestMountID = 0

	if _, err := eng.Run(context.Background(), cfg); err == nil {
		t.Fatal("expected an error for a network destination without a mount ID")
	}
	if _, err := os.Stat(filepath.Join(shareDest, "a.txt")); !os.IsNotExist(err) {
		t.Error("nothing should be written when the run is refused")
	}
}
