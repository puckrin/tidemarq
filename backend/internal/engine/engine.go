// Package engine implements the core file synchronisation logic.
package engine

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/tidemarq/tidemarq/internal/conflicts"
	"github.com/tidemarq/tidemarq/internal/delta"
	"github.com/tidemarq/tidemarq/internal/filter"
	"github.com/tidemarq/tidemarq/internal/hasher"
	"github.com/tidemarq/tidemarq/internal/manifest"
	"github.com/tidemarq/tidemarq/internal/mountfs"
	"github.com/tidemarq/tidemarq/internal/versions"
)

// ErrDestinationMissing is returned when the destination folder is gone for a
// job that has synced before. Recreating it could write a full copy onto the
// host disk while a drive or share is unmounted, so the run stops instead.
var ErrDestinationMissing = errors.New("destination folder is missing — is the drive or share mounted?")

// errMidFilePause is returned by syncFile when a pause fires during a file transfer.
var errMidFilePause = errors.New("paused mid-file")

// Phase labels describe the dominant activity at the moment a Progress event is emitted.
// The UI uses these to give the user an accurate picture of what the engine is doing
// rather than conflating compare-and-skip work with actual byte transfer.
const (
	PhaseScanning     = "scanning"     // walking the source tree; totals not yet known
	PhaseComparing    = "comparing"    // evaluating a file (metadata or hash) without writing
	PhaseTransferring = "transferring" // bytes are actively being written to the destination
	PhaseVerifying    = "verifying"    // post-copy hash check against the destination
)

// Config holds the parameters for a single sync run.
type Config struct {
	JobID            int64
	Mode             string // one-way-backup | one-way-mirror | two-way
	ConflictStrategy string // ask-user | newest-wins | largest-wins | source-wins | destination-wins
	SourcePath       string
	DestinationPath  string
	// SourceFS and DestFS are optional MountFS implementations. When set they
	// override SourcePath/DestinationPath for all filesystem I/O. Use this for
	// network mounts (SFTP, SMB). When nil, a LocalFS rooted at SourcePath /
	// DestinationPath is created automatically (backward-compatible).
	SourceFS         mountfs.MountFS
	DestFS           mountfs.MountFS
	BandwidthLimitKB int64            // 0 = unlimited
	Workers          int              // 0 = defaultWorkers
	// HashAlgo selects the file integrity hash algorithm: "sha256" (default) or "blake3".
	// An empty string defaults to "sha256" for backward compatibility.
	HashAlgo         string
	// FullChecksum forces full file hashing of the source before every copy decision,
	// regardless of whether the file metadata matches the manifest.
	// Default (false) uses a metadata fast-path: if size and mtime match the manifest
	// entry, the file is skipped without reading its contents, and copies use a single
	// streaming pass that computes hashes inline. Recommended for large or network sources.
	FullChecksum     bool
	// UseDelta enables rolling-checksum delta transfer for local filesystem paths.
	// When true and an existing destination file is found, the engine computes an
	// Adler-32/BLAKE3 block signature of the destination, diffs the source against it,
	// and transfers only changed regions. Falls back to a full copy if the delta offers
	// no benefit (>= 90 % literals) or if the destination does not yet exist.
	// Has no effect for remote mount destinations.
	UseDelta         bool
	// DeltaBlockSize is the fixed block size (bytes) used for delta signature computation.
	// 0 uses the default of 2048 bytes. Larger values reduce memory use for the signature
	// but coarsen the change granularity.
	DeltaBlockSize   int
	// DeltaMinBytes is the minimum source file size (bytes) before delta transfer is
	// attempted. Files smaller than this are always copied in full. 0 uses a default of
	// 65536 bytes.
	DeltaMinBytes    int64
	// Filters, when non-nil, drops every source file the ruleset excludes from
	// the run entirely — the engine treats excluded files as if they did not
	// exist in the source tree. This is correct for both backup (file is not
	// copied) and mirror (file is not copied, AND its absence does not cause
	// a destination delete since the manifest doesn't know about it). nil =
	// no filtering (legacy behaviour).
	Filters          *filter.Ruleset
	OnProgress       func(Progress)   // called after each file is processed; may be nil
	// OnScan is called periodically during the directory walk with the running count of
	// files and bytes discovered so far. Throttled to a low rate (≈4/s). May be nil.
	OnScan           func(filesScanned int, bytesScanned int64)
	// OnFileStart is called immediately before a file begins evaluation (before any
	// hashing or copy decision). It is rate-limited by the caller. May be nil.
	OnFileStart      func(relPath string)
	// OnFileCopyStart is called immediately before bytes start moving for a copy.
	// Only fires when a copy is actually needed — not for skipped files.
	// Not throttled: copies are already infrequent. May be nil.
	OnFileCopyStart  func(relPath string)
	// OnCopyProgress is called periodically during a file transfer with the number
	// of bytes written so far for the current file only. The engine sets this
	// internally per-file (jobs.go should not set it). May be nil.
	OnCopyProgress   func(bytesSoFar int64)
	// OnReadProgress is called periodically while a file is read for hashing
	// (verify runs and FullChecksum), with the bytes of the current file
	// reviewed so far. Set internally per-file, like OnCopyProgress. May be nil.
	OnReadProgress func(bytesSoFar int64)
	PauseCh          <-chan struct{}   // closed or sent on to request a graceful pause
	VersionsSvc      *versions.Service // may be nil; used to snapshot before overwrite
	ConflictsSvc     *conflicts.Service // may be nil; used to record conflicts
	// DestMountID is the mount DestFS was opened from (0 for local destinations).
	// Required for mirror mode against a network mount so quarantined files can
	// be found again for restore and expiry.
	DestMountID int64
	// QuarantineLocation is where mirror-mode deletions go on a network-mount
	// destination: versions.LocationDestination (default) or LocationLocal.
	QuarantineLocation string
	// VerifyDestination makes this a verify run (one-way modes only): every
	// source file and its destination copy are read and hashed. Matching pairs
	// have their hash recorded in the manifest; a destination copy that is
	// missing or differs is reported via OnVerifyMismatch and re-copied from the
	// source. Mirror-mode deletions are handled as in a normal run.
	VerifyDestination bool
	// OnVerifyMismatch is called for each destination file a verify run found
	// missing or different, before it is re-copied. May be nil.
	OnVerifyMismatch func(relPath, reason string)
}

// Verify-run mismatch reasons passed to OnVerifyMismatch.
const (
	MismatchMissing = "missing on destination"
	MismatchContent = "content differs from source"
)

// Progress is emitted after each file is processed during a run, and periodically
// during the scanning phase.
//
// Phase labels: see the Phase* constants. An empty Phase string means the event
// pre-dates the phase-aware emitters (legacy callers should not encounter this).
//
// BytesReviewed and BytesCopied are reported as separate cumulative counters so the
// UI can show "we looked at X, only Y bytes were actually written." BytesDone is kept
// as an alias of BytesCopied for backward compatibility with existing consumers.
type Progress struct {
	Phase         string
	FilesDone     int
	FilesTotal    int   // final source file count; 0 during the scanning phase
	FilesSkipped  int
	FilesScanned  int   // running count of files discovered during scanning; frozen at the total once scan completes
	BytesScanned  int64 // running total of source bytes discovered during scanning; frozen at the total once scan completes
	BytesDone     int64 // alias of BytesCopied; retained so existing consumers keep working
	BytesReviewed int64 // cumulative size of files the engine has evaluated
	BytesCopied   int64 // cumulative bytes written to the destination
	RateKBs       float64
	CurrentFile   string
	FileAction    string // "copied" | "skipped" | "removing" | "present"
}

// Result summarises the outcome of a sync run.
type Result struct {
	FilesCopied   int
	FilesSkipped  int
	BytesReviewed int64 // cumulative size of files the engine evaluated
	BytesCopied   int64
	Conflicts     int  // files that had conflicts (auto-resolved or pending)
	Quarantined   int  // files moved to quarantine
	Mismatched    int  // verify runs: destination copies found missing or different (re-copied)
	Paused        bool // true if the run was halted by a pause signal
	Errors        []FileError
}

// FileError records a transfer failure for a specific file.
type FileError struct {
	Path string
	Err  error
}

// ErrVerifyTwoWay is returned for a verify run on a two-way job: two-way runs
// already hash both sides, and "re-copy from source" has no meaning there.
var ErrVerifyTwoWay = errors.New("verify is only available for one-way jobs")

// Engine executes sync jobs using the provided manifest store.
type Engine struct {
	manifest *manifest.Store
}

// New creates an Engine backed by the given manifest store.
func New(m *manifest.Store) *Engine {
	return &Engine{manifest: m}
}

// Run executes a sync job in the mode specified by cfg.Mode.
func (e *Engine) Run(ctx context.Context, cfg Config) (*Result, error) {
	if cfg.Mode == "two-way" && cfg.VerifyDestination {
		return nil, ErrVerifyTwoWay
	}
	if cfg.Mode == "two-way" && (cfg.SourceFS != nil || cfg.DestFS != nil) {
		return nil, errTwoWayMounts
	}
	if err := e.ensureDestination(ctx, cfg); err != nil {
		return nil, err
	}
	switch cfg.Mode {
	case "one-way-mirror":
		return e.runMirror(ctx, cfg)
	case "two-way":
		return e.runTwoWay(ctx, cfg)
	default: // one-way-backup
		return e.runBackup(ctx, cfg)
	}
}

// -------------------------------------------------------------------------
// one-way-backup: copy new/changed source files to dest; never delete dest.
// -------------------------------------------------------------------------

func (e *Engine) runBackup(ctx context.Context, cfg Config) (*Result, error) {
	srcFS, dstFS := resolveFS(cfg)

	files, err := scanFS(ctx, srcFS, cfg.Workers, cfg.Filters, scanReporter(cfg))
	if err != nil {
		return nil, fmt.Errorf("scanning source: %w", err)
	}

	total := len(files)
	var bytesToReview int64
	for _, fi := range files {
		bytesToReview += fi.Size
	}
	result := &Result{}
	var mu sync.Mutex
	done := 0
	var bytesReviewed, bytesCopied int64
	rt := &rateTracker{start: time.Now()}
	defer func() { result.BytesReviewed = bytesReviewed }()

	for _, fi := range files {
		if paused, ctxErr := checkPause(ctx, cfg.PauseCh); paused {
			result.Paused = true
			return result, nil
		} else if ctxErr != nil {
			return result, ctxErr
		}

		// Attach a per-file mid-copy progress callback so stats update during large
		// file transfers, not just after each file completes.
		prevReviewed := bytesReviewed
		prevCopied := bytesCopied
		fileCfg := cfg
		fileCfg.OnVerifyMismatch = countMismatch(cfg, result, &mu)
		fileCfg.OnCopyProgress = func(bytesSoFar int64) {
			// Inside the streaming copy, source bytes read == destination bytes written
			// (TeeReader). Both reviewed and copied advance in lockstep here.
			partialReviewed := prevReviewed + bytesSoFar
			partialCopied := prevCopied + bytesSoFar
			emitProgress(cfg.OnProgress, Progress{
				Phase:         PhaseTransferring,
				FilesDone:     done,
				FilesTotal:    total,
				FilesSkipped:  result.FilesSkipped,
				FilesScanned:  total,
				BytesScanned:  bytesToReview,
				BytesDone:     partialCopied,
				BytesReviewed: partialReviewed,
				BytesCopied:   partialCopied,
				RateKBs:       rt.rate(partialCopied),
			})
		}
		fileCfg.OnReadProgress = readProgress(cfg, fi.RelPath, rt, func() Progress {
			return Progress{
				FilesDone:     done,
				FilesTotal:    total,
				FilesSkipped:  result.FilesSkipped,
				FilesScanned:  total,
				BytesScanned:  bytesToReview,
				BytesDone:     prevCopied,
				BytesReviewed: prevReviewed,
				BytesCopied:   prevCopied,
			}
		})

		copied, skipped, written, ferr := e.syncFileFS(ctx, fileCfg, srcFS, dstFS, fi, false)
		if errors.Is(ferr, errMidFilePause) {
			result.Paused = true
			return result, nil
		}

		mu.Lock()
		if ferr != nil {
			result.Errors = append(result.Errors, FileError{Path: fi.RelPath, Err: ferr})
		} else {
			result.FilesCopied += copied
			result.FilesSkipped += skipped
			result.BytesCopied += written
		}
		done++
		bytesReviewed += fi.Size
		bytesCopied += written
		mu.Unlock()

		action := "skipped"
		phase := PhaseComparing
		if copied > 0 {
			action = "copied"
			phase = PhaseTransferring
		}
		emitProgress(cfg.OnProgress, Progress{
			Phase:         phase,
			FilesDone:     done,
			FilesTotal:    total,
			FilesSkipped:  result.FilesSkipped,
			FilesScanned:  total,
			BytesScanned:  bytesToReview,
			BytesDone:     bytesCopied,
			BytesReviewed: bytesReviewed,
			BytesCopied:   bytesCopied,
			RateKBs:       rt.rate(bytesCopied),
			CurrentFile:   fi.RelPath,
			FileAction:    action,
		})
	}
	return result, nil
}

// -------------------------------------------------------------------------
// one-way-mirror: like backup, but quarantines dest files deleted from source.
// -------------------------------------------------------------------------

func (e *Engine) runMirror(ctx context.Context, cfg Config) (*Result, error) {
	srcFS, dstFS := resolveFS(cfg)

	// Mirror mode deletes destination files that no longer exist on source.
	// Those deletions must be recoverable (soft delete to quarantine). For a
	// network mount the quarantine record has to name the mount so restore
	// and expiry can reach the file later; refuse rather than guess.
	localDst, isLocalDst := dstFS.(*mountfs.LocalFS)
	if !isLocalDst && cfg.DestMountID == 0 {
		return nil, fmt.Errorf("mirror mode against a network destination requires its mount ID for quarantine")
	}

	srcFiles, err := scanFS(ctx, srcFS, cfg.Workers, cfg.Filters, scanReporter(cfg))
	if err != nil {
		return nil, fmt.Errorf("scanning source: %w", err)
	}
	// Apply the same filter to destination so excluded files are invisible to
	// the engine on both sides — in mirror mode this prevents the destination
	// copy of a filtered file from being treated as "missing from source" and
	// quarantined.
	destFiles, err := scanFS(ctx, dstFS, cfg.Workers, cfg.Filters, nil)
	if err != nil {
		return nil, fmt.Errorf("scanning destination: %w", err)
	}

	srcIndex := indexFiles(srcFiles)

	// Total = unique files across both sides. Files present in both are counted
	// once (in the source pass); only destination-only files add to the total.
	destOnlyCount := 0
	for _, df := range destFiles {
		if _, inSrc := srcIndex[df.RelPath]; !inSrc {
			destOnlyCount++
		}
	}
	total := len(srcFiles) + destOnlyCount
	var bytesToReview int64
	for _, fi := range srcFiles {
		bytesToReview += fi.Size
	}

	result := &Result{}
	var mu sync.Mutex // guards result.Mismatched (see countMismatch)
	done := 0
	var bytesReviewed, bytesCopied int64
	rt := &rateTracker{start: time.Now()}
	defer func() { result.BytesReviewed = bytesReviewed }()

	// Copy new/changed source files to destination.
	for _, fi := range srcFiles {
		if paused, ctxErr := checkPause(ctx, cfg.PauseCh); paused {
			result.Paused = true
			return result, nil
		} else if ctxErr != nil {
			return result, ctxErr
		}

		// Attach a per-file mid-copy progress callback so stats update during large
		// file transfers, not just after each file completes.
		prevReviewed := bytesReviewed
		prevCopied := bytesCopied
		fileCfg := cfg
		fileCfg.OnVerifyMismatch = countMismatch(cfg, result, &mu)
		fileCfg.OnCopyProgress = func(bytesSoFar int64) {
			partialReviewed := prevReviewed + bytesSoFar
			partialCopied := prevCopied + bytesSoFar
			emitProgress(cfg.OnProgress, Progress{
				Phase:         PhaseTransferring,
				FilesDone:     done,
				FilesTotal:    total,
				FilesSkipped:  result.FilesSkipped,
				FilesScanned:  total,
				BytesScanned:  bytesToReview,
				BytesDone:     partialCopied,
				BytesReviewed: partialReviewed,
				BytesCopied:   partialCopied,
				RateKBs:       rt.rate(partialCopied),
			})
		}
		fileCfg.OnReadProgress = readProgress(cfg, fi.RelPath, rt, func() Progress {
			return Progress{
				FilesDone:     done,
				FilesTotal:    total,
				FilesSkipped:  result.FilesSkipped,
				FilesScanned:  total,
				BytesScanned:  bytesToReview,
				BytesDone:     prevCopied,
				BytesReviewed: prevReviewed,
				BytesCopied:   prevCopied,
			}
		})

		copied, skipped, written, ferr := e.syncFileFS(ctx, fileCfg, srcFS, dstFS, fi, false)
		if errors.Is(ferr, errMidFilePause) {
			result.Paused = true
			return result, nil
		}
		if ferr != nil {
			result.Errors = append(result.Errors, FileError{Path: fi.RelPath, Err: ferr})
		} else {
			result.FilesCopied += copied
			result.FilesSkipped += skipped
			result.BytesCopied += written
		}
		done++
		bytesReviewed += fi.Size
		bytesCopied += written
		action := "skipped"
		phase := PhaseComparing
		if copied > 0 {
			action = "copied"
			phase = PhaseTransferring
		}
		emitProgress(cfg.OnProgress, Progress{
			Phase:         phase,
			FilesDone:     done,
			FilesTotal:    total,
			FilesSkipped:  result.FilesSkipped,
			FilesScanned:  total,
			BytesScanned:  bytesToReview,
			BytesDone:     bytesCopied,
			BytesReviewed: bytesReviewed,
			BytesCopied:   bytesCopied,
			RateKBs:       rt.rate(bytesCopied),
			CurrentFile:   fi.RelPath,
			FileAction:    action,
		})
	}

	// Quarantine (or remove) destination files that no longer exist in source.
	for _, destFi := range destFiles {
		if _, inSrc := srcIndex[destFi.RelPath]; inSrc {
			// File still exists on source — already processed and counted in the
			// source pass. Skip entirely to avoid double-counting.
			continue
		}
		// Soft delete only (CLAUDE.md rule): without a versions service the
		// file is left in place and reported, never removed.
		if cfg.VersionsSvc == nil {
			result.Errors = append(result.Errors, FileError{Path: destFi.RelPath, Err: fmt.Errorf("quarantine: versions service not configured")})
		} else {
			var qErr error
			if isLocalDst {
				destPath := filepath.Join(localDst.Root(), filepath.FromSlash(destFi.RelPath))
				_, qErr = cfg.VersionsSvc.Quarantine(ctx, cfg.JobID, destFi.RelPath, destPath, localDst.Root(), effectiveAlgo(cfg))
			} else {
				_, qErr = cfg.VersionsSvc.QuarantineFS(ctx, versions.FSQuarantineParams{
					JobID:       cfg.JobID,
					RelPath:     destFi.RelPath,
					DestFS:      dstFS,
					DestMountID: cfg.DestMountID,
					DestRoot:    cfg.DestinationPath,
					Location:    cfg.QuarantineLocation,
					Algo:        effectiveAlgo(cfg),
					KnownHash:   e.trustedManifestHash(ctx, cfg, destFi),
				})
			}
			if qErr != nil {
				result.Errors = append(result.Errors, FileError{Path: destFi.RelPath, Err: fmt.Errorf("quarantine: %w", qErr)})
			} else {
				result.Quarantined++
				_ = e.manifest.Delete(ctx, cfg.JobID, destFi.RelPath)
			}
		}
		done++
		emitProgress(cfg.OnProgress, Progress{
			Phase:         PhaseComparing,
			FilesDone:     done,
			FilesTotal:    total,
			FilesSkipped:  result.FilesSkipped,
			FilesScanned:  total,
			BytesScanned:  bytesToReview,
			BytesDone:     bytesCopied,
			BytesReviewed: bytesReviewed,
			BytesCopied:   bytesCopied,
			RateKBs:       rt.rate(bytesCopied),
			CurrentFile:   destFi.RelPath,
			FileAction:    "removing",
		})
	}

	return result, nil
}

// -------------------------------------------------------------------------
// two-way: bidirectional sync with conflict detection.
// -------------------------------------------------------------------------

var errTwoWayMounts = errors.New("two-way sync with network mounts is not yet supported; use one-way-backup or one-way-mirror")

// ensureDestination makes sure the destination root exists before a run.
// On a job's first run (no manifest entries yet) a missing destination is
// created. Once the job has synced, a missing destination most likely means
// an unmounted drive or share, so the run fails with ErrDestinationMissing
// rather than writing a full copy somewhere unexpected.
func (e *Engine) ensureDestination(ctx context.Context, cfg Config) error {
	_, dstFS := resolveFS(cfg)
	_, err := dstFS.Stat("")
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("checking destination: %w", err)
	}
	synced, err := e.manifest.HasEntries(ctx, cfg.JobID)
	if err != nil {
		return fmt.Errorf("checking job history: %w", err)
	}
	if synced {
		return ErrDestinationMissing
	}
	if err := dstFS.MkdirAll(""); err != nil {
		return fmt.Errorf("creating destination: %w", err)
	}
	return nil
}

func (e *Engine) runTwoWay(ctx context.Context, cfg Config) (*Result, error) {

	srcFiles, err := scanDir(ctx, cfg.SourcePath, cfg.Workers, cfg.Filters, scanReporter(cfg))
	if err != nil {
		return nil, fmt.Errorf("scanning source: %w", err)
	}
	// Same filter to both sides; see runMirror for rationale.
	destFiles, err := scanDir(ctx, cfg.DestinationPath, cfg.Workers, cfg.Filters, nil)
	if err != nil {
		return nil, fmt.Errorf("scanning destination: %w", err)
	}

	srcIndex := indexFiles(srcFiles)
	destIndex := indexFiles(destFiles)
	strategy := cfg.ConflictStrategy
	if strategy == "" {
		strategy = "ask-user"
	}

	// Total = unique files across both sides. Files present in both are counted
	// once (in the source pass); only destination-only files add to the total.
	destOnlyCount := 0
	for _, df := range destFiles {
		if _, inSrc := srcIndex[df.RelPath]; !inSrc {
			destOnlyCount++
		}
	}
	total := len(srcFiles) + destOnlyCount
	var bytesToReview int64
	for _, fi := range srcFiles {
		bytesToReview += fi.Size
	}
	for _, df := range destFiles {
		if _, inSrc := srcIndex[df.RelPath]; !inSrc {
			bytesToReview += df.Size
		}
	}
	result := &Result{}
	done := 0
	var bytesReviewed int64 // local mirror; bytesCopied lives on result.BytesCopied
	rt := &rateTracker{start: time.Now()}
	defer func() { result.BytesReviewed = bytesReviewed }()

	algo := effectiveAlgo(cfg)

	// --- Source files ---
	for _, srcFi := range srcFiles {
		if paused, ctxErr := checkPause(ctx, cfg.PauseCh); paused {
			result.Paused = true
			return result, nil
		} else if ctxErr != nil {
			return result, ctxErr
		}

		srcPath := filepath.Join(cfg.SourcePath, filepath.FromSlash(srcFi.RelPath))
		destPath := filepath.Join(cfg.DestinationPath, filepath.FromSlash(srcFi.RelPath))

		srcState, err := conflicts.StatFile(srcPath, algo)
		if err != nil {
			result.Errors = append(result.Errors, FileError{Path: srcFi.RelPath, Err: err})
			done++
			continue
		}

		entry, err := e.manifest.Get(ctx, cfg.JobID, srcFi.RelPath)
		if err != nil && !errors.Is(err, manifest.ErrNotFound) {
			result.Errors = append(result.Errors, FileError{Path: srcFi.RelPath, Err: err})
			done++
			continue
		}
		destState, err := conflicts.StatFile(destPath, algo)
		if err != nil {
			result.Errors = append(result.Errors, FileError{Path: srcFi.RelPath, Err: err})
			done++
			continue
		}
		// An entry adopted by a one-way first run (see adoptExisting) has no
		// hash. Both sides matched its size and mtime when it was recorded, so
		// a side that still matches them is unchanged since then: its current
		// hash is the synced hash. If neither matches, there is no usable
		// history and the file is handled as new.
		if entry != nil && entry.ContentHash == "" {
			entry = withAdoptedHash(entry, srcState, destState)
		}

		if entry == nil {
			// File is new on source side.
			if !destState.Exists || destState.ContentHash == srcState.ContentHash {
				// Dest doesn't have it or already matches — copy src→dest.
				written, ferr := e.transferFile(ctx, cfg, srcPath, destPath, srcFi, srcState.ContentHash)
				if errors.Is(ferr, errMidFilePause) {
					result.Paused = true
					return result, nil
				}
				if ferr != nil {
					result.Errors = append(result.Errors, FileError{Path: srcFi.RelPath, Err: ferr})
				} else {
					result.FilesCopied++
					result.BytesCopied += written
				}
			} else {
				// Both sides have a different file with no history — conflict.
				written, ferr := e.handleTwoWayConflict(ctx, cfg, srcFi.RelPath, srcPath, destPath, srcState, destState, strategy, result)
				result.BytesCopied += written
				if errors.Is(ferr, errMidFilePause) {
					result.Paused = true
					return result, nil
				}
				if ferr != nil {
					result.Errors = append(result.Errors, FileError{Path: srcFi.RelPath, Err: ferr})
				}
			}
		} else {
			// File has sync history.
			isConflict, srcChanged, destChanged := conflicts.Detect(entry.ContentHash, srcState, destState)

			switch {
			case isConflict:
				written, ferr := e.handleTwoWayConflict(ctx, cfg, srcFi.RelPath, srcPath, destPath, srcState, destState, strategy, result)
				result.BytesCopied += written
				if errors.Is(ferr, errMidFilePause) {
					result.Paused = true
					return result, nil
				}
				if ferr != nil {
					result.Errors = append(result.Errors, FileError{Path: srcFi.RelPath, Err: ferr})
				}

			case srcChanged && destChanged:
				// Both sides changed but Detect confirmed they are identical (same content hash).
				// This happens after conflict resolution: the winning version is on both sides
				// but the manifest still holds the pre-conflict hash.  Update the manifest so
				// subsequent runs see this file as in sync without re-detecting a conflict.
				_ = e.manifest.Put(ctx, &manifest.Entry{
					JobID:       cfg.JobID,
					RelPath:     srcFi.RelPath,
					ContentHash: srcState.ContentHash,
					HashAlgo:    algo,
					SizeBytes:   srcState.Size,
					ModTime:     srcState.ModTime,
					Permissions: srcFi.Permissions,
					SyncedAt:    time.Now(),
				})
				result.FilesSkipped++

			case srcChanged && !destChanged:
				// Source updated — copy src→dest.
				if cfg.VersionsSvc != nil && destState.Exists {
					_, _ = cfg.VersionsSvc.Snapshot(ctx, cfg.JobID, srcFi.RelPath, destPath, algo)
				}
				written, ferr := e.transferFile(ctx, cfg, srcPath, destPath, srcFi, srcState.ContentHash)
				if errors.Is(ferr, errMidFilePause) {
					result.Paused = true
					return result, nil
				}
				if ferr != nil {
					result.Errors = append(result.Errors, FileError{Path: srcFi.RelPath, Err: ferr})
				} else {
					result.FilesCopied++
					result.BytesCopied += written
				}

			case !srcChanged && destChanged:
				// Dest updated — copy dest→src.
				if cfg.VersionsSvc != nil {
					_, _ = cfg.VersionsSvc.Snapshot(ctx, cfg.JobID, srcFi.RelPath, srcPath, algo)
				}
				written, ferr := e.transferFile(ctx, cfg, destPath, srcPath, srcFi, destState.ContentHash)
				if errors.Is(ferr, errMidFilePause) {
					result.Paused = true
					return result, nil
				}
				if ferr != nil {
					result.Errors = append(result.Errors, FileError{Path: srcFi.RelPath, Err: ferr})
				} else {
					result.FilesCopied++
					result.BytesCopied += written
				}

			default:
				// Neither side changed — skip.
				result.FilesSkipped++
			}
		}

		done++
		bytesReviewed += srcFi.Size
		emitProgress(cfg.OnProgress, Progress{
			Phase:         twoWayPhase(result.BytesCopied),
			FilesDone:     done,
			FilesTotal:    total,
			FilesSkipped:  result.FilesSkipped,
			FilesScanned:  total,
			BytesScanned:  bytesToReview,
			BytesDone:     result.BytesCopied,
			BytesReviewed: bytesReviewed,
			BytesCopied:   result.BytesCopied,
			RateKBs:       rt.rate(result.BytesCopied),
			CurrentFile:   srcFi.RelPath,
		})
	}

	// --- Dest-only files (new on destination side) ---
	for _, destFi := range destFiles {
		if _, inSrc := srcIndex[destFi.RelPath]; inSrc {
			// Already processed and counted in the source pass — skip entirely.
			continue
		}

		if paused, ctxErr := checkPause(ctx, cfg.PauseCh); paused {
			result.Paused = true
			return result, nil
		} else if ctxErr != nil {
			return result, ctxErr
		}

		destPath := filepath.Join(cfg.DestinationPath, filepath.FromSlash(destFi.RelPath))
		srcPath := filepath.Join(cfg.SourcePath, filepath.FromSlash(destFi.RelPath))

		entry, err := e.manifest.Get(ctx, cfg.JobID, destFi.RelPath)
		if err != nil && !errors.Is(err, manifest.ErrNotFound) {
			result.Errors = append(result.Errors, FileError{Path: destFi.RelPath, Err: err})
			done++
			continue
		}

		if entry == nil {
			// Genuinely new file on dest — copy dest→src.
			destState, _ := conflicts.StatFile(destPath, algo)
			written, ferr := e.transferFile(ctx, cfg, destPath, srcPath, destFi, destState.ContentHash)
			if errors.Is(ferr, errMidFilePause) {
				result.Paused = true
				return result, nil
			}
			if ferr != nil {
				result.Errors = append(result.Errors, FileError{Path: destFi.RelPath, Err: ferr})
			} else {
				result.FilesCopied++
				result.BytesCopied += written
			}
		} else {
			// In manifest but no longer on source — source deleted it.
			if !inDestIndex(destIndex, destFi.RelPath) {
				done++
				continue
			}
			// Before quarantining, check whether the destination has been edited
			// since the last sync. If it has, this is a true conflict (source
			// deleted vs destination modified) and must surface in the queue —
			// silently moving the user's edit to quarantine would be destructive.
			destState, statErr := conflicts.StatFile(destPath, algo)
			switch {
			case statErr != nil:
				result.Errors = append(result.Errors, FileError{Path: destFi.RelPath, Err: statErr})
			case destState.ContentHash != entry.ContentHash:
				result.Conflicts++
				if cfg.ConflictsSvc != nil {
					srcDeleted := conflicts.FileState{HashAlgo: algo}
					_, _ = cfg.ConflictsSvc.Record(ctx, cfg.JobID, destFi.RelPath, strategy, "", srcDeleted, destState)
				}
			case cfg.VersionsSvc != nil:
				// Unchanged on destination since last sync — safe to propagate the delete.
				if _, err := cfg.VersionsSvc.Quarantine(ctx, cfg.JobID, destFi.RelPath, destPath, cfg.DestinationPath, algo); err != nil {
					result.Errors = append(result.Errors, FileError{Path: destFi.RelPath, Err: fmt.Errorf("quarantine: %w", err)})
				} else {
					result.Quarantined++
					_ = e.manifest.Delete(ctx, cfg.JobID, destFi.RelPath)
				}
			}
		}

		done++
		bytesReviewed += destFi.Size
		emitProgress(cfg.OnProgress, Progress{
			Phase:         twoWayPhase(result.BytesCopied),
			FilesDone:     done,
			FilesTotal:    total,
			FilesSkipped:  result.FilesSkipped,
			FilesScanned:  total,
			BytesScanned:  bytesToReview,
			BytesDone:     result.BytesCopied,
			BytesReviewed: bytesReviewed,
			BytesCopied:   result.BytesCopied,
			RateKBs:       rt.rate(result.BytesCopied),
			CurrentFile:   destFi.RelPath,
		})
	}

	return result, nil
}

// twoWayPhase reports the current phase for two-way sync progress events.
// Two-way doesn't have a clean phase boundary (compare and transfer interleave per
// file), so the heuristic is: if any bytes have been written so far, we're at least
// partially in the transferring phase. Otherwise we're still comparing.
func twoWayPhase(bytesCopied int64) string {
	if bytesCopied > 0 {
		return PhaseTransferring
	}
	return PhaseComparing
}

// handleTwoWayConflict applies the conflict strategy and records a conflict entry.
func (e *Engine) handleTwoWayConflict(
	ctx context.Context, cfg Config,
	relPath, srcPath, destPath string,
	srcState, destState conflicts.FileState,
	strategy string,
	result *Result,
) (int64, error) {
	result.Conflicts++

	algo := effectiveAlgo(cfg)

	// Snapshot the destination before any resolution may overwrite it.
	if cfg.VersionsSvc != nil && destState.Exists {
		_, _ = cfg.VersionsSvc.Snapshot(ctx, cfg.JobID, relPath, destPath, algo)
	}

	// AutoResolve picks the winner path. For ask-user it also renames the dest
	// copy to a .conflict.<ts> file (conflictPath) so both versions survive until
	// the user decides. For all other strategies conflictPath is empty.
	winnerPath, conflictPath, err := conflicts.AutoResolve(strategy, srcPath, destPath, srcState, destState)
	if err != nil {
		return 0, err
	}

	// Record the conflict in the DB (idempotent — returns the existing pending
	// record if one already exists for the same job+path).
	var conflictID int64
	if cfg.ConflictsSvc != nil {
		c, _ := cfg.ConflictsSvc.Record(ctx, cfg.JobID, relPath, strategy, conflictPath, srcState, destState)
		if c != nil {
			conflictID = c.ID
		}
	}

	// For ask-user: leave the filesystem untouched and keep the conflict pending
	// in the DB until the user resolves it via the API.
	if strategy == "ask-user" {
		return 0, nil
	}

	// For auto-resolution strategies: apply the winner to both sides so they converge.
	var written int64
	if winnerPath == srcPath {
		// Source wins: copy src → dest.
		fi := FileInfo{RelPath: relPath, ModTime: srcState.ModTime}
		if info, statErr := os.Stat(winnerPath); statErr == nil {
			fi.Permissions = info.Mode().Perm()
		}
		written, err = e.transferFile(ctx, cfg, srcPath, destPath, fi, srcState.ContentHash)
	} else {
		// Destination wins: copy dest → src so both sides converge on the winner.
		fi := FileInfo{RelPath: relPath, ModTime: destState.ModTime}
		if info, statErr := os.Stat(winnerPath); statErr == nil {
			fi.Permissions = info.Mode().Perm()
		}
		written, err = e.transferFile(ctx, cfg, destPath, srcPath, fi, destState.ContentHash)
	}

	// Mark the conflict as auto-resolved in the DB regardless of copy outcome.
	if cfg.ConflictsSvc != nil && conflictID != 0 {
		_ = cfg.ConflictsSvc.MarkAutoResolved(ctx, conflictID, strategy)
	}

	return written, err
}

// resolveFS returns the source and destination MountFS for a Config.
// If SourceFS/DestFS are nil, LocalFS instances are created from SourcePath/DestinationPath.
func resolveFS(cfg Config) (srcFS, dstFS mountfs.MountFS) {
	if cfg.SourceFS != nil {
		srcFS = cfg.SourceFS
	} else {
		srcFS = mountfs.NewLocalFS(cfg.SourcePath)
	}
	if cfg.DestFS != nil {
		dstFS = cfg.DestFS
	} else {
		dstFS = mountfs.NewLocalFS(cfg.DestinationPath)
	}
	return srcFS, dstFS
}

// transferFileFS copies srcRelPath from srcFS to dstRelPath on dstFS,
// verifies integrity, updates the manifest, and preserves metadata.
func (e *Engine) transferFileFS(ctx context.Context, cfg Config, srcFS, dstFS mountfs.MountFS, fi FileInfo, syncedHash string) (int64, error) {
	if cfg.OnFileCopyStart != nil {
		cfg.OnFileCopyStart(fi.RelPath)
	}

	// Ensure parent directory exists on destination.
	dstDir := pathDir(fi.RelPath)
	if dstDir != "" && dstDir != "." {
		if err := dstFS.MkdirAll(dstDir); err != nil {
			return 0, fmt.Errorf("mkdir: %w", err)
		}
	}

	written, paused, err := copyFSFile(srcFS, dstFS, fi.RelPath, fi.RelPath, cfg.BandwidthLimitKB, cfg.PauseCh)
	if err != nil {
		return 0, fmt.Errorf("copying file: %w", err)
	}
	if paused {
		_ = dstFS.Remove(fi.RelPath)
		return 0, errMidFilePause
	}

	algo := effectiveAlgo(cfg)
	destHash, err := hashFSFile(dstFS, fi.RelPath, algo)
	if err != nil {
		_ = dstFS.Remove(fi.RelPath)
		return 0, fmt.Errorf("hashing destination: %w", err)
	}
	if destHash != syncedHash {
		_ = dstFS.Remove(fi.RelPath)
		return 0, fmt.Errorf("checksum mismatch after transfer: src %s dest %s", syncedHash, destHash)
	}

	// Best-effort: give the copy the source's mtime (local and network mounts).
	setModTime(dstFS, fi.RelPath, fi.ModTime)

	if err := e.manifest.Put(ctx, &manifest.Entry{
		JobID:       cfg.JobID,
		RelPath:     fi.RelPath,
		ContentHash: syncedHash,
		HashAlgo:    algo,
		SizeBytes:   written,
		ModTime:     fi.ModTime,
		Permissions: fi.Permissions,
		SyncedAt:    time.Now(),
		DestModTime: observedModTime(dstFS, fi.RelPath),
	}); err != nil {
		return 0, fmt.Errorf("updating manifest: %w", err)
	}

	return written, nil
}

// transferFile copies from srcAbsPath to dstAbsPath, verifies integrity, updates the manifest.
// fi provides RelPath and metadata for the manifest record.
// syncedHash is the hash we expect srcAbsPath to have (pre-computed to avoid double-hashing).
// Used only by the two-way engine path (local-only).
func (e *Engine) transferFile(ctx context.Context, cfg Config, srcAbsPath, dstAbsPath string, fi FileInfo, syncedHash string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dstAbsPath), 0o755); err != nil {
		return 0, fmt.Errorf("mkdir: %w", err)
	}

	// Attempt delta transfer first; fall back to full copy on miss or error.
	written, usedDelta, deltaErr := tryDeltaTransfer(cfg, srcAbsPath, dstAbsPath)
	if deltaErr != nil {
		return 0, deltaErr
	}
	if !usedDelta {
		var paused bool
		var copyErr error
		written, paused, copyErr = copyFile(srcAbsPath, dstAbsPath, cfg.BandwidthLimitKB, cfg.PauseCh)
		if copyErr != nil {
			return 0, fmt.Errorf("copying file: %w", copyErr)
		}
		if paused {
			_ = os.Remove(dstAbsPath)
			return 0, errMidFilePause
		}
	}

	algo := effectiveAlgo(cfg)
	destHash, err := hasher.HashFile(algo, dstAbsPath)
	if err != nil {
		_ = os.Remove(dstAbsPath)
		return 0, fmt.Errorf("hashing destination: %w", err)
	}
	if destHash != syncedHash {
		_ = os.Remove(dstAbsPath)
		return 0, fmt.Errorf("checksum mismatch after transfer: src %s dest %s", syncedHash, destHash)
	}

	if err := os.Chmod(dstAbsPath, fi.Permissions); err != nil {
		// Non-fatal on Windows; log and continue.
		_ = err
	}
	if err := os.Chtimes(dstAbsPath, fi.ModTime, fi.ModTime); err != nil {
		return 0, fmt.Errorf("setting mtime: %w", err)
	}

	if err := e.manifest.Put(ctx, &manifest.Entry{
		JobID:       cfg.JobID,
		RelPath:     fi.RelPath,
		ContentHash: syncedHash,
		HashAlgo:    algo,
		SizeBytes:   written,
		ModTime:     fi.ModTime,
		Permissions: fi.Permissions,
		SyncedAt:    time.Now(),
	}); err != nil {
		return 0, fmt.Errorf("updating manifest: %w", err)
	}

	return written, nil
}

// syncFileFS decides whether to copy fi from srcFS to dstFS and does so.
// Returns (filesCopied, filesSkipped, bytesWritten, error).
//
// Default mode (FullChecksum=false): compares file size and mtime against the
// manifest entry as a fast-path skip decision. When a copy is needed, source and
// destination hashes are computed inline during the single copy pass — the source
// is only read once. Suitable for large or network-mounted sources.
//
// Full-checksum mode (FullChecksum=true): hashes the source in full before deciding
// whether to copy, then verifies the destination hash after copy. Guarantees
// bit-perfect accuracy at the cost of reading the source file at least once even
// when the result is "skip". Use when mtime accuracy cannot be trusted.
func (e *Engine) syncFileFS(ctx context.Context, cfg Config, srcFS, dstFS mountfs.MountFS, fi FileInfo, snapshot bool) (int, int, int64, error) {
	if cfg.OnFileStart != nil {
		cfg.OnFileStart(fi.RelPath)
	}

	entry, err := e.manifest.Get(ctx, cfg.JobID, fi.RelPath)
	if err != nil && !errors.Is(err, manifest.ErrNotFound) {
		return 0, 0, 0, fmt.Errorf("reading manifest: %w", err)
	}

	if cfg.VerifyDestination {
		return e.syncFileFSVerify(ctx, cfg, srcFS, dstFS, fi, entry)
	}
	if cfg.FullChecksum {
		return e.syncFileFSFull(ctx, cfg, srcFS, dstFS, fi, entry, snapshot)
	}

	// --- Default: metadata fast-path ---
	// Skip without reading any file content when the source's size+mtime match
	// the manifest entry and the destination copy is unchanged since the last
	// sync. Otherwise fall through and copy, which also repairs a destination
	// file that was edited or damaged.
	if entry != nil && fi.Size == entry.SizeBytes && mtimeMatch(fi.ModTime, entry.ModTime) {
		unchanged, err := e.destUnchanged(ctx, dstFS, entry)
		if err != nil {
			return 0, 0, 0, err
		}
		if unchanged {
			return 0, 1, 0, nil
		}
	}

	// No sync record yet, but the destination already holds a file with the
	// same size and mtime (e.g. a new job pointed at an existing copy): adopt
	// it instead of re-transferring. Recorded without a hash, because hashing
	// would mean reading every file — the cost this avoids. FullChecksum jobs
	// compare hashes instead (syncFileFSFull).
	if entry == nil {
		if adopted, err := e.adoptExisting(ctx, cfg, dstFS, fi, ""); err != nil || adopted {
			if err != nil {
				return 0, 0, 0, err
			}
			return 0, 1, 0, nil
		}
	}

	// Metadata mismatch or no prior sync record — snapshot if requested, then copy.
	if snapshot && cfg.VersionsSvc != nil {
		if lfs, ok := dstFS.(*mountfs.LocalFS); ok {
			destAbsPath := filepath.Join(lfs.Root(), filepath.FromSlash(fi.RelPath))
			if _, statErr := os.Stat(destAbsPath); statErr == nil {
				_, _ = cfg.VersionsSvc.Snapshot(ctx, cfg.JobID, fi.RelPath, destAbsPath, effectiveAlgo(cfg))
			}
		}
	}

	written, err := e.transferFileFSStreaming(ctx, cfg, srcFS, dstFS, fi)
	if err != nil {
		return 0, 0, 0, err
	}
	return 1, 0, written, nil
}

// syncFileFSVerify is the verify-run path: read and hash both the source file
// and its destination copy, whatever the metadata says. A matching pair is
// (re)recorded with its hash and the destination's current mtime, so later
// runs and quarantines have a trusted hash. A missing or different
// destination copy is reported and re-copied from the source; the copy is
// itself verified after transfer as usual.
func (e *Engine) syncFileFSVerify(ctx context.Context, cfg Config, srcFS, dstFS mountfs.MountFS, fi FileInfo, entry *manifest.Entry) (int, int, int64, error) {
	algo := effectiveAlgo(cfg)
	// Both sides are read, so each read counts for half of this file's share
	// of the review progress. A missing destination leaves only the source
	// read, which then counts in full.
	// Only a destination that is really absent counts as missing. Any other
	// failure to look it up (a dropped connection, access denied) fails this
	// file without reporting a mismatch: the copy may be perfectly fine.
	dInfo, statErr := dstFS.Stat(fi.RelPath)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return 0, 0, 0, fmt.Errorf("checking destination: %w", statErr)
	}
	dstPresent := statErr == nil && !dInfo.IsDir
	srcProgress, dstProgress := cfg.OnReadProgress, func(int64) {}
	if dstPresent && cfg.OnReadProgress != nil {
		srcProgress = func(n int64) { cfg.OnReadProgress(n / 2) }
		dstProgress = func(n int64) { cfg.OnReadProgress(fi.Size/2 + n/2) }
	}
	srcHash, paused, err := hashFSFileWithPause(srcFS, fi.RelPath, cfg.PauseCh, algo, srcProgress)
	if paused {
		return 0, 0, 0, errMidFilePause
	}
	if err != nil {
		return 0, 0, 0, fmt.Errorf("hashing source: %w", err)
	}

	reason := MismatchMissing
	if dstPresent {
		dstHash, paused, err := hashFSFileWithPause(dstFS, fi.RelPath, cfg.PauseCh, algo, dstProgress)
		if paused {
			return 0, 0, 0, errMidFilePause
		}
		if err != nil {
			return 0, 0, 0, fmt.Errorf("hashing destination: %w", err)
		}
		if dstHash == srcHash {
			if err := e.manifest.Put(ctx, &manifest.Entry{
				JobID:       cfg.JobID,
				RelPath:     fi.RelPath,
				ContentHash: srcHash,
				HashAlgo:    algo,
				SizeBytes:   fi.Size,
				ModTime:     fi.ModTime,
				Permissions: fi.Permissions,
				SyncedAt:    time.Now(),
				DestModTime: &dInfo.ModTime,
			}); err != nil {
				return 0, 0, 0, fmt.Errorf("updating manifest: %w", err)
			}
			return 0, 1, 0, nil
		}
		reason = MismatchContent
	}

	// A file never synced before is simply new, not a mismatch.
	if entry != nil && cfg.OnVerifyMismatch != nil {
		cfg.OnVerifyMismatch(fi.RelPath, reason)
	}
	written, err := e.transferFileFS(ctx, cfg, srcFS, dstFS, fi, srcHash)
	if err != nil {
		return 0, 0, 0, err
	}
	return 1, 0, written, nil
}

// readProgress returns an OnReadProgress callback that reports a file being
// read for hashing: the current file, marked "checking", with the bytes read
// added to the run's reviewed total. base supplies the run's counts so far.
// The rate shown is the read rate on verify runs, where reading is the work;
// otherwise it stays the copy rate.
func readProgress(cfg Config, relPath string, rt *rateTracker, base func() Progress) func(int64) {
	return func(bytesSoFar int64) {
		p := base()
		p.Phase = PhaseComparing
		p.BytesReviewed += bytesSoFar
		if cfg.VerifyDestination {
			p.RateKBs = rt.rate(p.BytesReviewed)
		} else {
			p.RateKBs = rt.rate(p.BytesCopied)
		}
		p.CurrentFile = relPath
		p.FileAction = "checking"
		emitProgress(cfg.OnProgress, p)
	}
}

// countMismatch wraps cfg.OnVerifyMismatch so a one-way run also tallies
// mismatches into result.Mismatched.
func countMismatch(cfg Config, result *Result, mu *sync.Mutex) func(relPath, reason string) {
	return func(relPath, reason string) {
		mu.Lock()
		result.Mismatched++
		mu.Unlock()
		if cfg.OnVerifyMismatch != nil {
			cfg.OnVerifyMismatch(relPath, reason)
		}
	}
}

// syncFileFSFull is the FullChecksum path: hash the source file in full first,
// use the hash to decide skip vs copy, then verify the destination after transfer.
func (e *Engine) syncFileFSFull(ctx context.Context, cfg Config, srcFS, dstFS mountfs.MountFS, fi FileInfo, entry *manifest.Entry, snapshot bool) (int, int, int64, error) {
	algo := effectiveAlgo(cfg)
	srcHash, paused, err := hashFSFileWithPause(srcFS, fi.RelPath, cfg.PauseCh, algo, cfg.OnReadProgress)
	if paused {
		return 0, 0, 0, errMidFilePause
	}
	if err != nil {
		return 0, 0, 0, fmt.Errorf("hashing source: %w", err)
	}

	if entry != nil && entry.ContentHash == srcHash {
		unchanged, err := e.destUnchanged(ctx, dstFS, entry)
		if err != nil {
			return 0, 0, 0, err
		}
		if unchanged {
			return 0, 1, 0, nil
		}
	}

	// No sync record yet: adopt an existing destination file only if its
	// content hash matches the source.
	if entry == nil {
		if adopted, err := e.adoptExisting(ctx, cfg, dstFS, fi, srcHash); err != nil || adopted {
			if err != nil {
				return 0, 0, 0, err
			}
			return 0, 1, 0, nil
		}
	}

	if snapshot && cfg.VersionsSvc != nil {
		if lfs, ok := dstFS.(*mountfs.LocalFS); ok {
			destAbsPath := filepath.Join(lfs.Root(), filepath.FromSlash(fi.RelPath))
			if _, statErr := os.Stat(destAbsPath); statErr == nil {
				_, _ = cfg.VersionsSvc.Snapshot(ctx, cfg.JobID, fi.RelPath, destAbsPath, algo)
			}
		}
	}

	written, err := e.transferFileFS(ctx, cfg, srcFS, dstFS, fi, srcHash)
	if err != nil {
		return 0, 0, 0, err
	}
	return 1, 0, written, nil
}

// transferFileFSStreaming copies fi from srcFS to dstFS in a single streaming pass,
// computing hashes for both source and destination inline during the copy.
// This avoids the separate pre-copy source hash read used in the FullChecksum path.
func (e *Engine) transferFileFSStreaming(ctx context.Context, cfg Config, srcFS, dstFS mountfs.MountFS, fi FileInfo) (int64, error) {
	if cfg.OnFileCopyStart != nil {
		cfg.OnFileCopyStart(fi.RelPath)
	}

	dstDir := pathDir(fi.RelPath)
	if dstDir != "" && dstDir != "." {
		if err := dstFS.MkdirAll(dstDir); err != nil {
			return 0, fmt.Errorf("mkdir: %w", err)
		}
	}

	// When both sides are local and delta is enabled, attempt a delta transfer
	// before falling back to the streaming copy path.
	if cfg.UseDelta {
		if srcLocal, ok := srcFS.(*mountfs.LocalFS); ok {
			if dstLocal, ok := dstFS.(*mountfs.LocalFS); ok {
				srcAbsPath := filepath.Join(srcLocal.Root(), filepath.FromSlash(fi.RelPath))
				dstAbsPath := filepath.Join(dstLocal.Root(), filepath.FromSlash(fi.RelPath))
				written, usedDelta, deltaErr := tryDeltaTransfer(cfg, srcAbsPath, dstAbsPath)
				if deltaErr != nil {
					return 0, deltaErr
				}
				if usedDelta {
					if cfg.OnFileCopyStart != nil {
						cfg.OnFileCopyStart(fi.RelPath)
					}
					algo := effectiveAlgo(cfg)
					srcHash, err := hasher.HashFile(algo, srcAbsPath)
					if err != nil {
						return 0, fmt.Errorf("hashing source after delta: %w", err)
					}
					dstHash, err := hasher.HashFile(algo, dstAbsPath)
					if err != nil {
						_ = os.Remove(dstAbsPath)
						return 0, fmt.Errorf("hashing dest after delta: %w", err)
					}
					if srcHash != dstHash {
						_ = os.Remove(dstAbsPath)
						return 0, fmt.Errorf("checksum mismatch after delta: src %s dest %s", srcHash, dstHash)
					}
					_ = dstLocal.Chtimes(fi.RelPath, fi.ModTime)
					if fi.Permissions != 0 {
						_ = dstLocal.Chmod(fi.RelPath, fi.Permissions)
					}
					if err := e.manifest.Put(ctx, &manifest.Entry{
						JobID:       cfg.JobID,
						RelPath:     fi.RelPath,
						ContentHash: srcHash,
						HashAlgo:    algo,
						SizeBytes:   written,
						ModTime:     fi.ModTime,
						Permissions: fi.Permissions,
						SyncedAt:    time.Now(),
						DestModTime: observedModTime(dstFS, fi.RelPath),
					}); err != nil {
						return 0, fmt.Errorf("updating manifest: %w", err)
					}
					return written, nil
				}
			}
		}
	}

	srcFile, err := srcFS.Open(fi.RelPath)
	if err != nil {
		return 0, fmt.Errorf("opening source: %w", err)
	}
	defer srcFile.Close()

	dstFile, err := dstFS.Create(fi.RelPath)
	if err != nil {
		return 0, fmt.Errorf("creating destination: %w", err)
	}
	// Intentionally NOT deferred: the final flush/fsync error surfaces on
	// Close, and discarding it (as a deferred Close would) leaves the manifest
	// claiming a hash the on-disk bytes do not match. Every error path below
	// closes and removes the partial destination explicitly.

	algo := effectiveAlgo(cfg)
	srcHasher := newHasher(algo)

	// Single pass: throttled read → tee to src hasher → write to dest file.
	// The destination hash is read back from disk after Close so flush/fsync
	// failures that an in-memory MultiWriter view would miss still fail the
	// transfer.
	throttled := newThrottledReader(srcFile, cfg.BandwidthLimitKB, cfg.PauseCh)
	tee := io.TeeReader(throttled, srcHasher)
	var dst io.Writer = dstFile
	if cfg.OnCopyProgress != nil {
		dst = &progressWriter{w: dst, onUpdate: cfg.OnCopyProgress}
	}
	written, copyErr := io.Copy(dst, tee)

	closeAndRemove := func() {
		_ = dstFile.Close()
		_ = dstFS.Remove(fi.RelPath)
	}

	if tr, ok := throttled.(*throttledReader); ok && tr.paused {
		closeAndRemove()
		return 0, errMidFilePause
	}
	if copyErr != nil {
		closeAndRemove()
		return 0, fmt.Errorf("copying file: %w", copyErr)
	}

	if err := dstFile.Close(); err != nil {
		_ = dstFS.Remove(fi.RelPath)
		return 0, fmt.Errorf("closing destination: %w", err)
	}

	srcHash := hex.EncodeToString(srcHasher.Sum(nil))
	dstHash, err := hashFSFile(dstFS, fi.RelPath, algo)
	if err != nil {
		_ = dstFS.Remove(fi.RelPath)
		return 0, fmt.Errorf("hashing destination: %w", err)
	}
	if srcHash != dstHash {
		_ = dstFS.Remove(fi.RelPath)
		return 0, fmt.Errorf("checksum mismatch after transfer: src %s dest %s", srcHash, dstHash)
	}

	// Best-effort: give the copy the source's mtime (local and network mounts);
	// POSIX permissions are only applied on local destinations.
	setModTime(dstFS, fi.RelPath, fi.ModTime)
	if lfs, ok := dstFS.(*mountfs.LocalFS); ok && fi.Permissions != 0 {
		_ = lfs.Chmod(fi.RelPath, fi.Permissions)
	}

	if err := e.manifest.Put(ctx, &manifest.Entry{
		JobID:       cfg.JobID,
		RelPath:     fi.RelPath,
		ContentHash: srcHash,
		HashAlgo:    algo,
		SizeBytes:   written,
		ModTime:     fi.ModTime,
		Permissions: fi.Permissions,
		SyncedAt:    time.Now(),
		DestModTime: observedModTime(dstFS, fi.RelPath),
	}); err != nil {
		return 0, fmt.Errorf("updating manifest: %w", err)
	}

	return written, nil
}

// withAdoptedHash fills in the synced hash of a hashless (adopted) manifest
// entry from whichever side still matches its recorded size and mtime, or
// returns nil when neither does.
func withAdoptedHash(entry *manifest.Entry, src, dest conflicts.FileState) *manifest.Entry {
	unchanged := func(s conflicts.FileState) bool {
		return s.Exists && s.Size == entry.SizeBytes && mtimeMatch(s.ModTime, entry.ModTime)
	}
	switch {
	case unchanged(dest):
		entry.ContentHash = dest.ContentHash
	case unchanged(src):
		entry.ContentHash = src.ContentHash
	default:
		return nil
	}
	return entry
}

// adoptExisting records fi in the manifest without copying when the
// destination already has a matching file and there is no sync record for it.
// A match is same size and same mtime (to the second); when srcHash is given
// (FullChecksum), the destination's content hash must also equal it, and is
// recorded. Returns false when the file still needs copying.
func (e *Engine) adoptExisting(ctx context.Context, cfg Config, dstFS mountfs.MountFS, fi FileInfo, srcHash string) (bool, error) {
	dInfo, err := dstFS.Stat(fi.RelPath)
	if err != nil || dInfo.IsDir || dInfo.Size != fi.Size || !mtimeMatch(dInfo.ModTime, fi.ModTime) {
		return false, nil
	}
	algo := effectiveAlgo(cfg)
	if srcHash != "" {
		dstHash, err := hashFSFile(dstFS, fi.RelPath, algo)
		if err != nil || dstHash != srcHash {
			return false, nil
		}
	}
	if err := e.manifest.Put(ctx, &manifest.Entry{
		JobID:       cfg.JobID,
		RelPath:     fi.RelPath,
		ContentHash: srcHash,
		HashAlgo:    algo,
		SizeBytes:   fi.Size,
		ModTime:     fi.ModTime,
		Permissions: fi.Permissions,
		SyncedAt:    time.Now(),
		DestModTime: &dInfo.ModTime,
	}); err != nil {
		return false, fmt.Errorf("updating manifest: %w", err)
	}
	return true, nil
}

// destUnchanged reports whether the destination copy of a file that the
// manifest says is in sync still looks like the copy tidemarq last wrote:
// present, same size, and (when recorded) same mtime. It reads no content,
// so a destination file edited, truncated or replaced since the last sync is
// noticed for the price of a stat, and the caller re-copies it from source.
//
// Entries recorded before dest_mod_time existed have no destination mtime;
// the first check backfills it from the current file when the size matches.
func (e *Engine) destUnchanged(ctx context.Context, dstFS mountfs.MountFS, entry *manifest.Entry) (bool, error) {
	dInfo, err := dstFS.Stat(entry.RelPath)
	if err != nil || dInfo.IsDir || dInfo.Size != entry.SizeBytes {
		return false, nil
	}
	if entry.DestModTime == nil {
		backfilled := *entry
		backfilled.DestModTime = &dInfo.ModTime
		if err := e.manifest.Put(ctx, &backfilled); err != nil {
			return false, fmt.Errorf("updating manifest: %w", err)
		}
		return true, nil
	}
	return mtimeMatch(dInfo.ModTime, *entry.DestModTime), nil
}

// observedModTime returns the mtime the destination file has right now (after
// any Chtimes), or nil if it cannot be read. Recording what is actually on the
// destination, rather than the source mtime we asked for, keeps the later
// comparison correct on shares that ignore or round mtime changes.
func observedModTime(mfs mountfs.MountFS, relPath string) *time.Time {
	info, err := mfs.Stat(relPath)
	if err != nil {
		return nil
	}
	t := info.ModTime
	return &t
}

// setModTime sets relPath's mtime on mfs when the filesystem supports it.
// Best-effort: a share that refuses only loses the metadata, not the copy.
func setModTime(mfs mountfs.MountFS, relPath string, mtime time.Time) {
	if ts, ok := mfs.(mountfs.TimeSetter); ok {
		_ = ts.Chtimes(relPath, mtime)
	}
}

// mtimeMatch reports whether two timestamps are equal at 1-second precision.
// This handles filesystems with coarse mtime resolution (e.g. FAT32 at 2 s,
// or SFTP servers that truncate sub-second components).
func mtimeMatch(a, b time.Time) bool {
	return a.Unix() == b.Unix()
}

// -------------------------------------------------------------------------
// helpers
// -------------------------------------------------------------------------

func checkPause(ctx context.Context, pauseCh <-chan struct{}) (paused bool, ctxErr error) {
	if pauseCh != nil {
		select {
		case <-pauseCh:
			return true, nil
		default:
		}
	}
	return false, ctx.Err()
}

func emitProgress(fn func(Progress), p Progress) {
	if fn != nil {
		fn(p)
	}
}

// scanReporter returns the callback handed to scanFS/scanDir during the scanning
// phase. It fans out to cfg.OnScan (for callers that want raw counts) and to
// cfg.OnProgress (so the standard progress channel sees scan-phase events with
// Phase=PhaseScanning and running scan totals). Returns nil when neither callback
// is set, so the scanner can skip throttling work entirely.
func scanReporter(cfg Config) func(int, int64) {
	if cfg.OnScan == nil && cfg.OnProgress == nil {
		return nil
	}
	return func(filesScanned int, bytesScanned int64) {
		if cfg.OnScan != nil {
			cfg.OnScan(filesScanned, bytesScanned)
		}
		if cfg.OnProgress != nil {
			cfg.OnProgress(Progress{
				Phase:        PhaseScanning,
				FilesScanned: filesScanned,
				BytesScanned: bytesScanned,
			})
		}
	}
}

func indexFiles(files []FileInfo) map[string]FileInfo {
	m := make(map[string]FileInfo, len(files))
	for _, f := range files {
		m[f.RelPath] = f
	}
	return m
}

func inDestIndex(idx map[string]FileInfo, relPath string) bool {
	_, ok := idx[relPath]
	return ok
}

// tryDeltaTransfer attempts a rolling-checksum delta transfer from srcAbsPath to
// dstAbsPath. It returns (bytesWritten, true, nil) on success, (0, false, nil)
// when delta is not applicable or not beneficial (caller should fall back to a
// full copy), or (0, false, err) on a hard failure that should be propagated.
//
// Delta is skipped when:
//   - cfg.UseDelta is false
//   - the source file is smaller than DeltaMinBytes (default 64 KiB)
//   - the destination file does not yet exist
//   - the computed delta would transfer >= 90% of the file as literals
//
// On any non-fatal internal error (e.g. signature computation, diff) the
// function degrades gracefully to (0, false, nil) so the caller can retry
// with a plain copy.
func tryDeltaTransfer(cfg Config, srcAbsPath, dstAbsPath string) (int64, bool, error) {
	if !cfg.UseDelta {
		return 0, false, nil
	}

	minBytes := cfg.DeltaMinBytes
	if minBytes <= 0 {
		minBytes = 65536
	}

	srcInfo, err := os.Stat(srcAbsPath)
	if err != nil || srcInfo.Size() < minBytes {
		return 0, false, nil
	}
	if _, err := os.Stat(dstAbsPath); err != nil {
		return 0, false, nil // dest doesn't exist yet — full copy required
	}

	blockSize := cfg.DeltaBlockSize
	if blockSize <= 0 {
		blockSize = delta.DefaultBlockSize
	}

	sig, err := delta.ComputeSignatureFile(dstAbsPath, blockSize)
	if err != nil {
		return 0, false, nil // non-fatal: fall back to full copy
	}

	srcFile, err := os.Open(srcAbsPath)
	if err != nil {
		return 0, false, nil
	}
	defer srcFile.Close()

	ops, stats, err := delta.Diff(srcFile, sig)
	if err != nil {
		return 0, false, nil
	}

	// Not worth it if nearly everything is new content.
	if stats.LiteralFraction() >= 0.9 {
		return 0, false, nil
	}

	if err := delta.Apply(dstAbsPath, dstAbsPath, ops); err != nil {
		// Apply failed after potentially modifying the dest — treat as hard error.
		return 0, false, fmt.Errorf("delta apply: %w", err)
	}

	return delta.SizeBytes(ops), true, nil
}

// effectiveAlgo returns the hash algorithm for cfg, defaulting to hasher.Default
// when HashAlgo is empty. This ensures backward compatibility with configs created
// before HashAlgo was added.
// trustedManifestHash returns the manifest's content hash for a destination
// file when its size and mtime still match what was last synced, so a remote
// quarantine record can carry it. Returns "" when unknown (no entry, metadata
// changed, or a different algorithm); the quarantine then records no hash.
func (e *Engine) trustedManifestHash(ctx context.Context, cfg Config, fi FileInfo) string {
	m, err := e.manifest.Get(ctx, cfg.JobID, fi.RelPath)
	if err != nil || m == nil || m.HashAlgo != effectiveAlgo(cfg) || m.SizeBytes != fi.Size {
		return ""
	}
	// fi is the destination file. It matches the record if its mtime equals
	// the destination mtime recorded at sync time or, for older entries, the
	// source mtime (copies to local disk carry the source's mtime).
	if (m.DestModTime != nil && mtimeMatch(*m.DestModTime, fi.ModTime)) || mtimeMatch(m.ModTime, fi.ModTime) {
		return m.ContentHash
	}
	return ""
}

func effectiveAlgo(cfg Config) string {
	if cfg.HashAlgo == "" {
		return hasher.Default
	}
	return cfg.HashAlgo
}

// newHasher returns a hash.Hash for algo. Panics if algo is unregistered — callers
// should only pass values from effectiveAlgo, which returns known algorithms.
func newHasher(algo string) hash.Hash {
	h, err := hasher.New(algo)
	if err != nil {
		panic("engine: " + err.Error())
	}
	return h
}

// hashFSFile computes the content hash of relPath within mfs using algo.
func hashFSFile(mfs mountfs.MountFS, relPath, algo string) (string, error) {
	f, err := mfs.Open(relPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return hasher.HashReader(algo, f)
}

// hashFSFileWithPause computes the content hash of relPath within mfs using algo,
// checking pauseCh before each 32 KB chunk. Returns (hash, paused, error).
// When paused is true the returned hash is empty and no error is set.
// onRead, if non-nil, is called at most every 250 ms with the bytes read so far.
func hashFSFileWithPause(mfs mountfs.MountFS, relPath string, pauseCh <-chan struct{}, algo string, onRead func(int64)) (string, bool, error) {
	f, err := mfs.Open(relPath)
	if err != nil {
		return "", false, err
	}
	defer f.Close()

	h := newHasher(algo)
	buf := make([]byte, 32*1024)
	var read int64
	var lastFire time.Time
	for {
		if pauseCh != nil {
			select {
			case <-pauseCh:
				return "", true, nil
			default:
			}
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			read += int64(n)
			if onRead != nil && time.Since(lastFire) >= 250*time.Millisecond {
				lastFire = time.Now()
				onRead(read)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", false, readErr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), false, nil
}

// copyFSFile copies srcRelPath from srcFS to dstRelPath on dstFS, applying an
// optional bandwidth limit (KB/s) and honouring pauseCh mid-transfer.
// Returns bytes written and whether the copy was interrupted by a pause signal.
func copyFSFile(srcFS, dstFS mountfs.MountFS, srcRelPath, dstRelPath string, bwLimitKBs int64, pauseCh <-chan struct{}) (int64, bool, error) {
	srcFile, err := srcFS.Open(srcRelPath)
	if err != nil {
		return 0, false, err
	}
	defer srcFile.Close()

	dstFile, err := dstFS.Create(dstRelPath)
	if err != nil {
		return 0, false, err
	}
	defer dstFile.Close()

	tr := newThrottledReader(srcFile, bwLimitKBs, pauseCh)
	written, err := io.Copy(dstFile, tr)

	if tr, ok := tr.(*throttledReader); ok && tr.paused {
		return written, true, nil
	}
	return written, false, err
}

// copyFile copies src to dst, applying an optional bandwidth limit (KB/s) and
// honouring pauseCh mid-transfer. Returns bytes written and whether the copy
// was interrupted by a pause signal.
func copyFile(src, dst string, bwLimitKBs int64, pauseCh <-chan struct{}) (int64, bool, error) {
	srcFile, err := os.Open(src)
	if err != nil {
		return 0, false, err
	}
	defer srcFile.Close()

	dstFile, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return 0, false, err
	}
	defer dstFile.Close()

	tr := newThrottledReader(srcFile, bwLimitKBs, pauseCh)
	written, err := io.Copy(dstFile, tr)

	if tr, ok := tr.(*throttledReader); ok && tr.paused {
		return written, true, nil
	}
	return written, false, err
}

// pathDir returns the parent directory of a forward-slash relPath.
// Returns "" if relPath has no parent (i.e. is a top-level file).
func pathDir(relPath string) string {
	idx := -1
	for i := len(relPath) - 1; i >= 0; i-- {
		if relPath[i] == '/' {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ""
	}
	return relPath[:idx]
}

// rateTracker computes a smoothed transfer rate.
type rateTracker struct {
	start time.Time
}

// progressWriter wraps an io.Writer and fires an optional callback every 250 ms
// with the total bytes written through it so far. Used for mid-copy progress events.
type progressWriter struct {
	w        io.Writer
	count    int64
	lastFire time.Time
	onUpdate func(int64)
}

func (pw *progressWriter) Write(p []byte) (n int, err error) {
	n, err = pw.w.Write(p)
	pw.count += int64(n)
	if pw.onUpdate != nil && time.Since(pw.lastFire) >= 250*time.Millisecond {
		pw.lastFire = time.Now()
		pw.onUpdate(pw.count)
	}
	return
}

func (rt *rateTracker) rate(bytesDone int64) float64 {
	elapsed := time.Since(rt.start).Seconds()
	if elapsed < 0.001 {
		return 0
	}
	return float64(bytesDone) / 1024 / elapsed
}
