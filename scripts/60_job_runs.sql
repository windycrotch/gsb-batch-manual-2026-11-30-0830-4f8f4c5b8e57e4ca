-- Job execution ownership and cancellation.
--
-- Jobs are executed by workers that own the job through a unique run id. Every
-- progress and status write made by an execution is guarded by that run id, so
-- a cancelled or restarted execution can never overwrite the state of the
-- execution that replaced it.
--
-- run_id           : run id of the execution that currently owns the job, NULL
--                    when no execution owns it (queued, terminal).
-- cancel_requested : set by the cancel endpoint, cleared when a new execution
--                    claims the job.
--
-- This migration is idempotent so it can be applied to an existing database.

ALTER TABLE jobs ADD COLUMN IF NOT EXISTS run_id varchar(128);
ALTER TABLE jobs ADD COLUMN IF NOT EXISTS cancel_requested boolean NOT NULL DEFAULT false;

CREATE INDEX IF NOT EXISTS jobs_run_id_index ON jobs (run_id);
