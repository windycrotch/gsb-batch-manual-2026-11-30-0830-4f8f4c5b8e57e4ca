package data

import (
	"os"
	"testing"

	"github.com/alfg/openencoder/api/types"
	"github.com/jmoiron/sqlx"
)

// TestLivePostgresGuards runs the production guarded SQL against a real
// Postgres server. It is skipped unless OPENENCODER_TEST_DSN is set, for
// example:
//
//	OPENENCODER_TEST_DSN="host=localhost port=5432 user=postgres password=postgres dbname=openencoder sslmode=disable" \
//	  go test ./api/data -run TestLivePostgresGuards
//
// The schema (scripts/10_schema.sql) must already be applied. It backs up the
// sqlmock-based guard tests with a check that the statements and guard clauses
// are valid Postgres.
func TestLivePostgresGuards(t *testing.T) {
	dsn := os.Getenv("OPENENCODER_TEST_DSN")
	if dsn == "" {
		t.Skip("OPENENCODER_TEST_DSN not set")
	}

	live, err := sqlx.Connect("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	old := connect
	connect = func() (*sqlx.DB, error) { return sqlx.Connect("postgres", dsn) }
	t.Cleanup(func() { connect = old })

	// Clean slate.
	if _, err := live.Exec(`DELETE FROM encode`); err != nil {
		t.Fatal(err)
	}
	if _, err := live.Exec(`DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}
	if _, err := live.Exec(`INSERT INTO jobs (guid,preset,status,source,destination) VALUES ('g1','p','queued','s','d')`); err != nil {
		t.Fatal(err)
	}
	if _, err := live.Exec(`INSERT INTO encode (job_id,progress) SELECT id,0 FROM jobs WHERE guid='g1'`); err != nil {
		t.Fatal(err)
	}
	var jobID int64
	if err := live.Get(&jobID, `SELECT id FROM jobs WHERE guid='g1'`); err != nil {
		t.Fatal(err)
	}

	j := JobsOp{}

	// Claim.
	state, claimed, err := j.ClaimJobRun("g1", "run-1")
	if err != nil || !claimed || state.RunID.String != "run-1" {
		t.Fatalf("claim: claimed=%v err=%v state=%+v", claimed, err, state)
	}

	// A second claim must lose.
	if _, claimed, err := j.ClaimJobRun("g1", "run-2"); err != nil || claimed {
		t.Fatalf("second claim should fail: claimed=%v err=%v", claimed, err)
	}

	// A progress write from the owner succeeds.
	if err := j.UpdateEncodeProgressForRun("g1", "run-1", 12.5, "2x", 30); err != nil {
		t.Fatalf("progress write: %v", err)
	}

	// A stale write is rejected.
	if err := j.UpdateEncodeProgressForRun("g1", "run-9", 99, "9x", 99); err != types.ErrStaleRun {
		t.Fatalf("stale write err=%v, want ErrStaleRun", err)
	}

	// A running job cannot be restarted in place.
	if restarted, err := j.RestartJobRunByGUID("g1"); err != nil || restarted {
		t.Fatalf("restart of running job: restarted=%v err=%v", restarted, err)
	}

	// Cancel wins over a racing completion.
	cancelled, err := j.RequestJobCancelByID(int(jobID))
	if err != nil || !cancelled {
		t.Fatalf("cancel: cancelled=%v err=%v", cancelled, err)
	}
	// The row is already terminal, so the finish is rejected as stale, but the
	// status it reports is cancelled.
	final, err := j.FinishJobRun("g1", "run-1", types.JobCompleted)
	if final != types.JobCancelled {
		t.Fatalf("final=%q, want cancelled", final)
	}
	if err != types.ErrStaleRun {
		t.Fatalf("finish err=%v, want ErrStaleRun after cancel", err)
	}

	// Cancelling again is a no-op.
	if cancelled, err := j.RequestJobCancelByID(int(jobID)); err != nil || cancelled {
		t.Fatalf("repeat cancel: cancelled=%v err=%v", cancelled, err)
	}

	// Restart now succeeds and queues the job.
	if restarted, err := j.RestartJobRunByGUID("g1"); err != nil || !restarted {
		t.Fatalf("restart of stopped job: restarted=%v err=%v", restarted, err)
	}
	status, _ := j.GetJobStatusByGUID("g1")
	if status != types.JobQueued {
		t.Fatalf("status=%q, want queued", status)
	}

	// Manual transition guards.
	if applied, err := j.UpdateJobStatusGuardedByID(jobID, types.JobCancelled, types.JobCompleted); err != nil || applied {
		t.Fatalf("guarded update should not apply: applied=%v err=%v", applied, err)
	}
	if applied, err := j.UpdateJobStatusGuardedByID(jobID, types.JobQueued, types.JobDownloading); err != nil || !applied {
		t.Fatalf("legal guarded update failed: applied=%v err=%v", applied, err)
	}

	// Progress was reset by the restart.
	job, _ := j.GetJobByID(jobID)
	if job.Progress.Float64 != 0 {
		t.Fatalf("progress=%v, want 0 after restart", job.Progress.Float64)
	}
}
