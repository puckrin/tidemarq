-- Per-job choice of where soft-deleted files go when the destination is a
-- network mount (SMB/SFTP):
--   'destination' (default) — renamed into .tidemarq-quarantine/ on the mount
--                             itself; zero-copy, space used on the share.
--   'local'                 — copied into <data_dir>/quarantine/<job_id>/ on
--                             the tidemarq host, then removed from the mount.
-- Local-filesystem destinations always quarantine in-tree and ignore this.
ALTER TABLE jobs ADD COLUMN quarantine_location TEXT NOT NULL DEFAULT 'destination';

-- Where a quarantined file physically lives:
--   quarantine_mount_id IS NULL     — quarantine_path is an absolute local path
--                                     (all entries created before this migration).
--   quarantine_mount_id IS NOT NULL — quarantine_path is relative to the mount
--                                     opened at quarantine_root.
-- No foreign key: a deleted mount must not silently reinterpret the row as a
-- local path. The versions service treats a missing mount as unrecoverable.
ALTER TABLE quarantine_entries ADD COLUMN quarantine_mount_id INTEGER;
ALTER TABLE quarantine_entries ADD COLUMN quarantine_root TEXT NOT NULL DEFAULT '';
