package versions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"time"

	"github.com/tidemarq/tidemarq/internal/db"
	"github.com/tidemarq/tidemarq/internal/hasher"
	"github.com/tidemarq/tidemarq/internal/mountfs"
	"github.com/tidemarq/tidemarq/internal/mounts"
)

// Quarantine locations for jobs whose destination is a network mount.
// Local-filesystem destinations always quarantine in-tree and ignore this.
const (
	// LocationDestination renames the file into .tidemarq-quarantine/ on the
	// mount itself: zero-copy, but uses space on the share.
	LocationDestination = "destination"
	// LocationLocal copies the file into <data_dir>/quarantine/<job_id>/ on the
	// tidemarq host, verifies it, then removes it from the mount.
	LocationLocal = "local"
)

// ValidLocation reports whether loc is an accepted quarantine location.
func ValidLocation(loc string) bool {
	return loc == LocationDestination || loc == LocationLocal
}

// ErrRestoreTargetExists is returned when restoring onto a network mount where
// a file already exists at the original path. Remote restores never overwrite.
var ErrRestoreTargetExists = errors.New("a file already exists at the original path")

// MountOpener opens a network mount rooted at a sub-path. *mounts.Service
// satisfies it.
type MountOpener interface {
	OpenAt(ctx context.Context, id int64, rootPath string) (mountfs.MountFS, error)
}

// Destination identifies a job's destination root: a local path when MountID
// is nil, otherwise Path is the sub-path within that mount.
type Destination struct {
	Path    string
	MountID *int64
}

// ConfigureMounts enables quarantine for network-mount destinations.
// localQuarantineDir is where LocationLocal stores files on the tidemarq host.
func (s *Service) ConfigureMounts(opener MountOpener, localQuarantineDir string) {
	s.mounts = opener
	s.localQuarantineDir = localQuarantineDir
}

// FSQuarantineParams describes a soft delete on a network-mount destination.
type FSQuarantineParams struct {
	JobID   int64
	RelPath string // job-relative, slash-separated
	// DestFS is the job's destination, opened at DestRoot within mount DestMountID.
	DestFS      mountfs.MountFS
	DestMountID int64
	DestRoot    string
	Location    string // LocationDestination or LocationLocal
	Algo        string
	// KnownHash, when non-empty, is recorded as the entry's content hash.
	// LocationDestination never reads the file to compute one, so the entry's
	// hash is "" when this is empty. LocationLocal always hashes during its copy.
	KnownHash string
}

// QuarantineFS soft-deletes p.RelPath from a network-mount destination.
// Returns (nil, nil) if the file is already gone.
func (s *Service) QuarantineFS(ctx context.Context, p FSQuarantineParams) (*db.QuarantineEntry, error) {
	info, err := p.DestFS.Stat(p.RelPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch p.Location {
	case LocationDestination, "":
		return s.quarantineOnMount(ctx, p, info)
	case LocationLocal:
		return s.quarantineToLocal(ctx, p, info)
	default:
		return nil, fmt.Errorf("unknown quarantine location %q", p.Location)
	}
}

// quarantineOnMount renames the file into .tidemarq-quarantine/ on the mount.
func (s *Service) quarantineOnMount(ctx context.Context, p FSQuarantineParams, info mountfs.FileInfo) (*db.QuarantineEntry, error) {
	// No hashing here: the move is a rename on the mount's own disk, so the
	// content cannot change, and reading the file over the network just to
	// fingerprint it cost as much as copying it (and failed on long reads).
	// The manifest hash is recorded when it is known; otherwise it stays "".
	hash := p.KnownHash

	qRel := path.Join(quarantineDirName, p.RelPath, strconv.FormatInt(time.Now().UnixNano(), 10))
	if err := p.DestFS.MkdirAll(path.Dir(qRel)); err != nil {
		return nil, err
	}
	if err := p.DestFS.Rename(p.RelPath, qRel); err != nil {
		return nil, fmt.Errorf("moving to quarantine: %w", err)
	}
	pruneEmptyMountDirs(p.DestFS, path.Dir(p.RelPath))

	mountID := p.DestMountID
	return s.recordQuarantine(ctx, &db.QuarantineEntry{
		JobID:             p.JobID,
		RelPath:           p.RelPath,
		QuarantinePath:    qRel,
		QuarantineMountID: &mountID,
		QuarantineRoot:    p.DestRoot,
		ContentHash:       hash,
		HashAlgo:          p.Algo,
		SizeBytes:         info.Size,
	})
}

// quarantineToLocal copies the file to the local quarantine store, verifies
// the copy, records it, and only then removes it from the mount.
func (s *Service) quarantineToLocal(ctx context.Context, p FSQuarantineParams, info mountfs.FileInfo) (*db.QuarantineEntry, error) {
	if s.localQuarantineDir == "" {
		return nil, errors.New("local quarantine directory not configured")
	}
	localPath := filepath.Join(s.localQuarantineDir, strconv.FormatInt(p.JobID, 10),
		filepath.FromSlash(p.RelPath), strconv.FormatInt(time.Now().UnixNano(), 10))

	hash, n, err := downloadVerified(p.DestFS, p.RelPath, localPath, p.Algo)
	if err != nil {
		return nil, fmt.Errorf("copying to local quarantine: %w", err)
	}
	if n != info.Size {
		_ = os.Remove(localPath)
		return nil, fmt.Errorf("copying to local quarantine: got %d bytes, expected %d", n, info.Size)
	}

	entry, err := s.recordQuarantine(ctx, &db.QuarantineEntry{
		JobID:          p.JobID,
		RelPath:        p.RelPath,
		QuarantinePath: localPath,
		ContentHash:    hash,
		HashAlgo:       p.Algo,
		SizeBytes:      n,
	})
	if err != nil {
		_ = os.Remove(localPath)
		pruneEmptyDirs(filepath.Dir(localPath), s.localQuarantineDir)
		return nil, err
	}

	// The verified copy and its record exist, so removing the original is now
	// a soft delete. If it fails, roll back so the file stays where it was.
	if err := p.DestFS.Remove(p.RelPath); err != nil {
		_ = s.db.DeleteQuarantineEntry(ctx, entry.ID)
		_ = os.Remove(localPath)
		pruneEmptyDirs(filepath.Dir(localPath), s.localQuarantineDir)
		return nil, fmt.Errorf("removing original after quarantine copy: %w", err)
	}
	pruneEmptyMountDirs(p.DestFS, path.Dir(p.RelPath))
	return entry, nil
}

// recordQuarantine fills in timestamps and retention, then inserts the entry.
func (s *Service) recordQuarantine(ctx context.Context, e *db.QuarantineEntry) (*db.QuarantineEntry, error) {
	// Read retention days fresh so changes take effect without a restart.
	retentionDays := 30
	if settings, sErr := s.db.GetSettings(ctx); sErr == nil {
		retentionDays = settings.QuarantineRetentionDays
	}
	now := time.Now().UTC()
	e.DeletedAt = now
	e.ExpiresAt = now.AddDate(0, 0, retentionDays)
	return s.db.CreateQuarantineEntry(ctx, e)
}

// RestoreQuarantineTo moves a quarantined file back to its original path in
// dest, wherever the quarantined copy lives.
func (s *Service) RestoreQuarantineTo(ctx context.Context, id int64, dest Destination) error {
	e, err := s.GetQuarantineEntry(ctx, id)
	if err != nil {
		return err
	}
	if time.Now().UTC().After(e.ExpiresAt) {
		return fmt.Errorf("quarantine entry %d has expired", id)
	}
	if e.QuarantineMountID == nil && dest.MountID == nil {
		return s.restoreLocal(ctx, e, dest.Path)
	}

	// Same mount and root: a rename on the server, no data moved.
	if e.QuarantineMountID != nil && dest.MountID != nil &&
		*e.QuarantineMountID == *dest.MountID && path.Clean(e.QuarantineRoot) == path.Clean(dest.Path) {
		mfs, err := s.openMount(ctx, *dest.MountID, dest.Path)
		if err != nil {
			return err
		}
		defer mfs.Close()
		if err := ensureAbsent(mfs, e.RelPath); err != nil {
			return err
		}
		if err := mfs.MkdirAll(path.Dir(e.RelPath)); err != nil {
			return err
		}
		if err := mfs.Rename(e.QuarantinePath, e.RelPath); err != nil {
			return fmt.Errorf("restoring from quarantine: %w", err)
		}
		pruneEmptyMountDirs(mfs, path.Dir(e.QuarantinePath))
		return s.db.MarkQuarantineRemoved(ctx, id, "restored")
	}

	// Different stores: stream across, verify, then remove the quarantined copy.
	srcFS, srcRel, err := s.openEntryStore(ctx, e)
	if err != nil {
		return err
	}
	defer srcFS.Close()
	dstFS, err := s.openDestination(ctx, dest)
	if err != nil {
		return err
	}
	defer dstFS.Close()

	if err := ensureAbsent(dstFS, e.RelPath); err != nil {
		return err
	}
	if err := copyVerified(srcFS, srcRel, dstFS, e.RelPath, e.HashAlgo); err != nil {
		return fmt.Errorf("restoring from quarantine: %w", err)
	}
	s.removeStoredFile(srcFS, srcRel, e)
	return s.db.MarkQuarantineRemoved(ctx, id, "restored")
}

// DeleteQuarantineFrom permanently removes a quarantined file and marks the
// record deleted. dest is the job's destination, used to bound the empty-dir
// cleanup for legacy in-tree local entries.
func (s *Service) DeleteQuarantineFrom(ctx context.Context, id int64, dest Destination) error {
	e, err := s.GetQuarantineEntry(ctx, id)
	if err != nil {
		return err
	}
	if e.QuarantineMountID == nil {
		if err := os.Remove(e.QuarantinePath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("deleting quarantined file: %w", err)
		}
		pruneEmptyDirs(filepath.Dir(e.QuarantinePath), s.localPruneRoot(e, dest.Path))
		return s.db.MarkQuarantineRemoved(ctx, id, "deleted")
	}

	mfs, err := s.openMount(ctx, *e.QuarantineMountID, e.QuarantineRoot)
	if errors.Is(err, mounts.ErrNotFound) {
		// The mount no longer exists, so the file can never be reached again.
		return s.db.MarkQuarantineRemoved(ctx, id, "deleted")
	}
	if err != nil {
		return err
	}
	defer mfs.Close()
	if err := mfs.Remove(e.QuarantinePath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("deleting quarantined file: %w", err)
	}
	pruneEmptyMountDirs(mfs, path.Dir(e.QuarantinePath))
	return s.db.MarkQuarantineRemoved(ctx, id, "deleted")
}

// ExpireQuarantine removes all active quarantine entries whose retention period
// has elapsed, deleting both the files and the database records.
// Local file removals are best-effort. A file on a network mount that cannot
// be reached keeps its record so the next sweep retries it; a record whose
// mount has been deleted is dropped.
func (s *Service) ExpireQuarantine(ctx context.Context) error {
	entries, err := s.db.ListExpiredQuarantineEntries(ctx)
	if err != nil {
		return err
	}

	type mountKey struct {
		id   int64
		root string
	}
	open := map[mountKey]mountfs.MountFS{}
	failed := map[mountKey]bool{}
	defer func() {
		for _, m := range open {
			m.Close()
		}
	}()

	done := make([]int64, 0, len(entries))
	for _, e := range entries {
		if e.QuarantineMountID == nil {
			_ = os.Remove(e.QuarantinePath) // best-effort: file may already be gone
			done = append(done, e.ID)
			continue
		}
		k := mountKey{*e.QuarantineMountID, e.QuarantineRoot}
		if failed[k] {
			continue
		}
		mfs, ok := open[k]
		if !ok {
			mfs, err = s.openMount(ctx, k.id, k.root)
			if errors.Is(err, mounts.ErrNotFound) {
				done = append(done, e.ID)
				continue
			}
			if err != nil {
				log.Printf("quarantine expiry: mount %d unreachable, will retry: %v", k.id, err)
				failed[k] = true
				continue
			}
			open[k] = mfs
		}
		if err := mfs.Remove(e.QuarantinePath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("quarantine expiry: removing %q from mount %d, will retry: %v", e.QuarantinePath, k.id, err)
			continue
		}
		pruneEmptyMountDirs(mfs, path.Dir(e.QuarantinePath))
		done = append(done, e.ID)
	}
	return s.db.DeleteQuarantineEntries(ctx, done)
}

// openMount opens mountID at root, failing clearly if mounts are not configured.
func (s *Service) openMount(ctx context.Context, mountID int64, root string) (mountfs.MountFS, error) {
	if s.mounts == nil {
		return nil, errors.New("network mounts not configured for quarantine")
	}
	return s.mounts.OpenAt(ctx, mountID, root)
}

// openDestination opens a job destination as a MountFS.
func (s *Service) openDestination(ctx context.Context, dest Destination) (mountfs.MountFS, error) {
	if dest.MountID == nil {
		return mountfs.NewLocalFS(dest.Path), nil
	}
	return s.openMount(ctx, *dest.MountID, dest.Path)
}

// openEntryStore opens wherever e's quarantined bytes live and returns the
// path of the file within it.
func (s *Service) openEntryStore(ctx context.Context, e *db.QuarantineEntry) (mountfs.MountFS, string, error) {
	if e.QuarantineMountID == nil {
		return mountfs.NewLocalFS(filepath.Dir(e.QuarantinePath)), filepath.Base(e.QuarantinePath), nil
	}
	mfs, err := s.openMount(ctx, *e.QuarantineMountID, e.QuarantineRoot)
	if err != nil {
		return nil, "", err
	}
	return mfs, e.QuarantinePath, nil
}

// removeStoredFile removes a quarantined copy after a successful restore and
// tidies the directories it leaves behind. Best-effort: the restore already
// succeeded, so a leftover copy is only wasted space.
func (s *Service) removeStoredFile(store mountfs.MountFS, rel string, e *db.QuarantineEntry) {
	if e.QuarantineMountID == nil {
		_ = os.Remove(e.QuarantinePath)
		pruneEmptyDirs(filepath.Dir(e.QuarantinePath), s.localPruneRoot(e, ""))
		return
	}
	_ = store.Remove(rel)
	pruneEmptyMountDirs(store, path.Dir(rel))
}

// localPruneRoot is the boundary for empty-dir cleanup above a local
// quarantined file: the local quarantine store if the file lives there,
// otherwise the job destination (legacy in-tree entries).
func (s *Service) localPruneRoot(e *db.QuarantineEntry, destPath string) string {
	if s.localQuarantineDir != "" {
		if rel, err := filepath.Rel(s.localQuarantineDir, e.QuarantinePath); err == nil && filepath.IsLocal(rel) {
			return s.localQuarantineDir
		}
	}
	if destPath == "" {
		// Unknown boundary: prune nothing rather than risk walking upwards.
		return filepath.Dir(e.QuarantinePath)
	}
	return destPath
}

// ensureAbsent returns ErrRestoreTargetExists if rel exists on mfs.
func ensureAbsent(mfs mountfs.MountFS, rel string) error {
	_, err := mfs.Stat(rel)
	if err == nil {
		return fmt.Errorf("%w: %s", ErrRestoreTargetExists, rel)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// hashMountFile hashes rel on mfs.
func hashMountFile(mfs mountfs.MountFS, rel, algo string) (string, error) {
	f, err := mfs.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return hasher.HashReader(algo, f)
}

// downloadVerified copies rel from mfs to localPath, hashing the bytes read,
// then re-hashes the written file and fails if the two differ.
func downloadVerified(mfs mountfs.MountFS, rel, localPath, algo string) (hash string, n int64, err error) {
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return "", 0, err
	}
	src, err := mfs.Open(rel)
	if err != nil {
		return "", 0, err
	}
	defer src.Close()

	tmp := localPath + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, err
	}
	counted := &countingWriter{w: out}
	hash, err = hasher.HashReader(algo, io.TeeReader(src, counted))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return "", 0, err
	}
	got, err := hasher.HashFile(algo, tmp)
	if err != nil || got != hash {
		_ = os.Remove(tmp)
		if err == nil {
			err = errors.New("hash mismatch after copy")
		}
		return "", 0, err
	}
	if err := os.Rename(tmp, localPath); err != nil {
		_ = os.Remove(tmp)
		return "", 0, err
	}
	return hash, counted.n, nil
}

// copyVerified streams srcRel on src to dstRel on dst via a temp name, checks
// the written bytes hash to what was read, then renames into place.
func copyVerified(src mountfs.MountFS, srcRel string, dst mountfs.MountFS, dstRel, algo string) error {
	in, err := src.Open(srcRel)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := dst.MkdirAll(path.Dir(dstRel)); err != nil {
		return err
	}
	tmp := dstRel + ".tidemarq-restore.tmp"
	out, err := dst.Create(tmp)
	if err != nil {
		return err
	}
	want, err := hasher.HashReader(algo, io.TeeReader(in, out))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = dst.Remove(tmp)
		return err
	}
	got, err := hashMountFile(dst, tmp, algo)
	if err != nil || got != want {
		_ = dst.Remove(tmp)
		if err == nil {
			err = errors.New("hash mismatch after copy")
		}
		return err
	}
	if err := dst.Rename(tmp, dstRel); err != nil {
		_ = dst.Remove(tmp)
		return err
	}
	return nil
}

// pruneEmptyMountDirs removes dir and each empty ancestor on mfs, stopping at
// the mount root or the first non-empty directory. Best-effort.
func pruneEmptyMountDirs(mfs mountfs.MountFS, dir string) {
	for {
		dir = path.Clean(dir)
		if dir == "." || dir == "/" || dir == "" {
			return
		}
		entries, err := mfs.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			return
		}
		if err := mfs.Remove(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
