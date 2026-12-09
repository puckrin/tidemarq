package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Job represents a row in the jobs table.
type Job struct {
	ID               int64      `json:"id"`
	Name             string     `json:"name"`
	SourcePath       string     `json:"source_path"`
	DestinationPath  string     `json:"destination_path"`
	SourceMountID    *int64     `json:"source_mount_id,omitempty"`
	DestMountID      *int64     `json:"dest_mount_id,omitempty"`
	Mode             string     `json:"mode"`
	Status           string     `json:"status"`
	BandwidthLimitKB int64      `json:"bandwidth_limit_kb"`
	ConflictStrategy string     `json:"conflict_strategy"`
	CronSchedule     string     `json:"cron_schedule"`
	WatchEnabled     bool       `json:"watch_enabled"`
	FullChecksum     bool       `json:"full_checksum"`
	HashAlgo         string     `json:"hash_algo"`
	UseDelta         bool       `json:"use_delta"`
	DeltaBlockSize   int64      `json:"delta_block_size"`
	DeltaMinBytes    int64      `json:"delta_min_bytes"`
	// FiltersJSON is the JSON-encoded filter.Ruleset for this job. The DB
	// layer stores it opaquely; internal/filter owns parsing and validation.
	// Default "{}" preserves pre-feature behaviour (no filtering).
	//
	// Hidden from JSON output (`json:"-"`) because callers consume the API
	// via a response wrapper that exposes a parsed `filters` object rather
	// than the raw blob.
	FiltersJSON      string     `json:"-"`
	// QuarantineLocation is where mirror-mode deletions go when the destination
	// is a network mount: "destination" (on the mount) or "local" (tidemarq's
	// data dir). Ignored for local-filesystem destinations.
	QuarantineLocation string     `json:"quarantine_location"`
	LastRunAt        *time.Time `json:"last_run_at,omitempty"`
	LastError        *string    `json:"last_error,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// CreateJobParams holds the fields required to create a job.
type CreateJobParams struct {
	Name             string
	SourcePath       string
	DestinationPath  string
	SourceMountID    *int64
	DestMountID      *int64
	Mode             string
	BandwidthLimitKB int64
	ConflictStrategy string
	CronSchedule     string
	WatchEnabled     bool
	FullChecksum     bool
	HashAlgo         string
	UseDelta         bool
	DeltaBlockSize   int64
	DeltaMinBytes    int64
	// FiltersJSON is the JSON-encoded filter.Ruleset. Empty string is replaced
	// with "{}" on insert so the column default is honoured even when callers
	// don't supply a value.
	FiltersJSON      string
	// QuarantineLocation: "destination" or "local". Empty means "destination".
	QuarantineLocation string
}

// UpdateJobParams holds the fields that may be updated on a job.
type UpdateJobParams struct {
	Name             string
	SourcePath       string
	DestinationPath  string
	SourceMountID    *int64
	DestMountID      *int64
	Mode             string
	BandwidthLimitKB int64
	ConflictStrategy string
	CronSchedule     string
	WatchEnabled     bool
	FullChecksum     bool
	HashAlgo         string
	UseDelta         bool
	DeltaBlockSize   int64
	DeltaMinBytes    int64
	// FiltersJSON is the JSON-encoded filter.Ruleset. Empty string is replaced
	// with "{}" so an Update can't accidentally wipe the column.
	FiltersJSON      string
	// QuarantineLocation: "destination" or "local". Empty means "destination".
	QuarantineLocation string
}

// JobNameExists reports whether a job with name already exists. Pass excludeID > 0
// to exclude a specific job (used by Update to allow keeping the same name).
func (db *DB) JobNameExists(ctx context.Context, name string, excludeID int64) (bool, error) {
	var count int
	var err error
	if excludeID > 0 {
		err = db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM jobs WHERE name = ? AND id != ?`, name, excludeID,
		).Scan(&count)
	} else {
		err = db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM jobs WHERE name = ?`, name,
		).Scan(&count)
	}
	return count > 0, err
}

// CreateJob inserts a new job and returns the created record.
func (db *DB) CreateJob(ctx context.Context, p CreateJobParams) (*Job, error) {
	if p.ConflictStrategy == "" {
		p.ConflictStrategy = "ask-user"
	}
	if p.FiltersJSON == "" {
		p.FiltersJSON = "{}"
	}
	if p.QuarantineLocation == "" {
		p.QuarantineLocation = "destination"
	}
	res, err := db.ExecContext(ctx,
		`INSERT INTO jobs (name, source_path, destination_path, source_mount_id, dest_mount_id, mode, bandwidth_limit_kb, conflict_strategy, cron_schedule, watch_enabled, full_checksum, hash_algo, use_delta, delta_block_size, delta_min_bytes, filters_json, quarantine_location)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Name, p.SourcePath, p.DestinationPath, p.SourceMountID, p.DestMountID, p.Mode, p.BandwidthLimitKB, p.ConflictStrategy, p.CronSchedule, p.WatchEnabled, p.FullChecksum, p.HashAlgo, p.UseDelta, p.DeltaBlockSize, p.DeltaMinBytes, p.FiltersJSON, p.QuarantineLocation,
	)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return db.GetJobByID(ctx, id)
}

// GetJobByID retrieves a job by primary key.
func (db *DB) GetJobByID(ctx context.Context, id int64) (*Job, error) {
	row := db.QueryRowContext(ctx,
		`SELECT id, name, source_path, destination_path, source_mount_id, dest_mount_id, mode, status, bandwidth_limit_kb,
		        conflict_strategy, cron_schedule, watch_enabled, full_checksum, hash_algo, use_delta, delta_block_size, delta_min_bytes,
		        filters_json, quarantine_location, last_run_at, last_error, created_at, updated_at
		 FROM jobs WHERE id = ?`, id,
	)
	return scanJobFrom(row)
}

// ListJobs returns all jobs ordered by name.
func (db *DB) ListJobs(ctx context.Context) ([]*Job, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT id, name, source_path, destination_path, source_mount_id, dest_mount_id, mode, status, bandwidth_limit_kb,
		        conflict_strategy, cron_schedule, watch_enabled, full_checksum, hash_algo, use_delta, delta_block_size, delta_min_bytes,
		        filters_json, quarantine_location, last_run_at, last_error, created_at, updated_at
		 FROM jobs ORDER BY name`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []*Job
	for rows.Next() {
		j, err := scanJobFrom(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// UpdateJob applies p to the job with the given ID.
func (db *DB) UpdateJob(ctx context.Context, id int64, p UpdateJobParams) (*Job, error) {
	if p.ConflictStrategy == "" {
		p.ConflictStrategy = "ask-user"
	}
	if p.FiltersJSON == "" {
		p.FiltersJSON = "{}"
	}
	if p.QuarantineLocation == "" {
		p.QuarantineLocation = "destination"
	}
	_, err := db.ExecContext(ctx,
		`UPDATE jobs SET name = ?, source_path = ?, destination_path = ?, source_mount_id = ?, dest_mount_id = ?,
		                 mode = ?, bandwidth_limit_kb = ?, conflict_strategy = ?, cron_schedule = ?, watch_enabled = ?,
		                 full_checksum = ?, hash_algo = ?, use_delta = ?, delta_block_size = ?, delta_min_bytes = ?,
		                 filters_json = ?, quarantine_location = ?,
		                 updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		p.Name, p.SourcePath, p.DestinationPath, p.SourceMountID, p.DestMountID,
		p.Mode, p.BandwidthLimitKB, p.ConflictStrategy, p.CronSchedule, p.WatchEnabled,
		p.FullChecksum, p.HashAlgo, p.UseDelta, p.DeltaBlockSize, p.DeltaMinBytes,
		p.FiltersJSON, p.QuarantineLocation, id,
	)
	if err != nil {
		return nil, err
	}
	return db.GetJobByID(ctx, id)
}

// DeleteJob removes a job and its manifest entries (cascade).
func (db *DB) DeleteJob(ctx context.Context, id int64) error {
	res, err := db.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateJobStatus updates the status and last_error of a job.
// If setLastRun is true, last_run_at is also set to the current time.
func (db *DB) UpdateJobStatus(ctx context.Context, id int64, status string, lastError *string, setLastRun bool) error {
	if setLastRun {
		now := time.Now().UTC()
		_, err := db.ExecContext(ctx,
			`UPDATE jobs SET status = ?, last_error = ?, last_run_at = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			status, lastError, now, id,
		)
		return err
	}
	_, err := db.ExecContext(ctx,
		`UPDATE jobs SET status = ?, last_error = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		status, lastError, id,
	)
	return err
}

type jobScanner interface {
	Scan(dest ...any) error
}

func scanJobFrom(s jobScanner) (*Job, error) {
	j := &Job{}
	var watchEnabled, fullChecksum, useDelta int
	err := s.Scan(
		&j.ID, &j.Name, &j.SourcePath, &j.DestinationPath, &j.SourceMountID, &j.DestMountID,
		&j.Mode, &j.Status, &j.BandwidthLimitKB, &j.ConflictStrategy, &j.CronSchedule,
		&watchEnabled, &fullChecksum, &j.HashAlgo, &useDelta, &j.DeltaBlockSize, &j.DeltaMinBytes,
		&j.FiltersJSON, &j.QuarantineLocation, &j.LastRunAt, &j.LastError, &j.CreatedAt, &j.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	j.WatchEnabled = watchEnabled != 0
	j.FullChecksum = fullChecksum != 0
	j.UseDelta = useDelta != 0
	return j, nil
}
