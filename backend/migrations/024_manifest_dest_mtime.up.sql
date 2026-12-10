-- The destination copy's own mtime as observed right after it was written (or
-- adopted). Lets a normal run notice a destination file that was edited or
-- damaged since the last sync without reading it. NULL for entries written
-- before this migration; the engine backfills it on the next run.
ALTER TABLE manifest_entries ADD COLUMN dest_mod_time DATETIME;
