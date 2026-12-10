-- Distinguish verify runs (read both sides of every file) from normal sync
-- runs, so a slow verify never seeds the ETA of the next sync run, and record
-- how many destination copies a verify run found missing or different.
ALTER TABLE job_runs ADD COLUMN kind TEXT NOT NULL DEFAULT 'sync';
ALTER TABLE job_runs ADD COLUMN files_mismatched INTEGER NOT NULL DEFAULT 0;
