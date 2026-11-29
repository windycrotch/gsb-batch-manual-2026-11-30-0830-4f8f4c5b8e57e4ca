package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/types"
	"github.com/gin-gonic/gin"
	"github.com/gocraft/work"
)

// The tests in this file exercise the HTTP job endpoints against an in-memory
// job store. They focus on the lifecycle rules that every entry point must
// obey: cancel, restart and manual status updates.

// memJobs is the subset of the data.Jobs interface used by the job handlers.
type memJobs struct {
	mu     sync.Mutex
	jobs   map[int64]*types.Job
	nextID int64
	log    []string
}

func newMemJobs() *memJobs {
	return &memJobs{jobs: map[int64]*types.Job{}, nextID: 0}
}

func (m *memJobs) add(status string) *types.Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	id := m.nextID
	job := &types.Job{
		ID:          id,
		GUID:        fmt.Sprintf("guid-%d", id),
		Preset:      "preset",
		Source:      "src.mp4",
		Destination: "dst/",
		Status:      status,
	}
	m.jobs[id] = job
	return job
}

func (m *memJobs) GetJobByID(id int64) (*types.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	copyJob := *job
	return &copyJob, nil
}

func (m *memJobs) GetJobByGUID(guid string) (*types.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range m.jobs {
		if job.GUID == guid {
			copyJob := *job
			return &copyJob, nil
		}
	}
	return nil, sql.ErrNoRows
}

func (m *memJobs) GetJobStatusByID(id int64) (string, error) {
	job, err := m.GetJobByID(id)
	if err != nil {
		return "", err
	}
	return job.Status, nil
}

func (m *memJobs) GetJobStatusByGUID(guid string) (string, error) {
	job, err := m.GetJobByGUID(guid)
	if err != nil {
		return "", err
	}
	return job.Status, nil
}

func (m *memJobs) RequestJobCancelByID(id int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[int64(id)]
	if !ok {
		return false, sql.ErrNoRows
	}
	if types.IsTerminalStatus(job.Status) {
		return false, nil
	}
	job.Status = types.JobCancelled
	m.log = append(m.log, "cancel:"+job.GUID)
	return true, nil
}

func (m *memJobs) RequestJobCancelByGUID(guid string) (bool, error) {
	m.mu.Lock()
	job, ok := m.jobsByGUIDLocked(guid)
	m.mu.Unlock()
	if !ok {
		return false, sql.ErrNoRows
	}
	return m.RequestJobCancelByID(int(job.ID))
}

func (m *memJobs) RestartJobRunByGUID(guid string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobsByGUIDLocked(guid)
	if !ok {
		return false, sql.ErrNoRows
	}
	if !types.CanRestart(job.Status) {
		return false, nil
	}
	job.Status = types.JobQueued
	m.log = append(m.log, "restart:"+job.GUID)
	return true, nil
}

func (m *memJobs) ResetJobRunByGUID(guid string) error { return nil }

func (m *memJobs) UpdateJobStatusGuardedByID(id int64, fromStatus string, toStatus string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[id]
	if !ok {
		return false, sql.ErrNoRows
	}
	if job.Status != fromStatus {
		return false, nil
	}
	job.Status = toStatus
	m.log = append(m.log, "update:"+job.GUID+":"+toStatus)
	return true, nil
}

func (m *memJobs) jobsByGUIDLocked(guid string) (*types.Job, bool) {
	for _, job := range m.jobs {
		if job.GUID == guid {
			return job, true
		}
	}
	return nil, false
}

func (m *memJobs) statusOf(id int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobs[id].Status
}

// The rest of the interface is unused by the handlers under test.
func (m *memJobs) GetJobs(offset, count int) *[]types.Job { return &[]types.Job{} }
func (m *memJobs) GetJobsCount() int                      { return len(m.jobs) }
func (m *memJobs) GetJobsStats() (*[]data.Stats, error)   { return &[]data.Stats{}, nil }
func (m *memJobs) CreateJob(job types.Job) *types.Job     { return &job }
func (m *memJobs) CreateEncode(ed types.Encode) *types.Encode {
	return &ed
}
func (m *memJobs) UpdateEncodeProbeByID(id int64, jsonString string) error { return nil }
func (m *memJobs) UpdateEncodeOptionsByID(id int64, options string) error  { return nil }
func (m *memJobs) UpdateTransferProgressByID(id int64, progress float64) error {
	return nil
}
func (m *memJobs) UpdateEncodeProgressByID(id int64, progress float64, speed string, fps float64) error {
	return nil
}
func (m *memJobs) UpdateJobByID(id int, job types.Job) *types.Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := job
	m.jobs[int64(id)] = &j
	return &j
}
func (m *memJobs) UpdateJobStatusByID(id int, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs[int64(id)].Status = status
	return nil
}
func (m *memJobs) UpdateJobStatusByGUID(guid string, status string) error { return nil }

func (m *memJobs) GetJobRunStateByGUID(guid string) (*types.JobRunState, error) {
	job, err := m.GetJobByGUID(guid)
	if err != nil {
		return nil, err
	}
	return &types.JobRunState{GUID: guid, Status: job.Status}, nil
}
func (m *memJobs) ClaimJobRun(guid string, runID string) (*types.JobRunState, bool, error) {
	return nil, false, nil
}
func (m *memJobs) UpdateJobRunStatus(guid string, runID string, status string) error { return nil }
func (m *memJobs) UpdateEncodeProbeForRun(guid string, runID string, jsonString string) error {
	return nil
}
func (m *memJobs) UpdateEncodeOptionsForRun(guid string, runID string, options string) error {
	return nil
}
func (m *memJobs) UpdateEncodeProgressForRun(guid string, runID string, progress float64, speed string, fps float64) error {
	return nil
}
func (m *memJobs) UpdateTransferProgressForRun(guid string, runID string, progress float64) error {
	return nil
}
func (m *memJobs) FinishJobRun(guid string, runID string, status string) (string, error) {
	return status, nil
}
func (m *memJobs) ReleaseJobRun(guid string, runID string) error { return nil }

// setupData installs a fake data store and a recording enqueue function for the
// duration of a test.
func setupData(t *testing.T) (*memJobs, *[]work.Q) {
	t.Helper()

	jobs := newMemJobs()
	oldNew := newData
	newData = func() *data.Data {
		d := data.New()
		// Replace only the job store; the handlers under test never touch the
		// other stores.
		d.Jobs = jobs
		return d
	}
	t.Cleanup(func() { newData = oldNew })

	enqueued := &[]work.Q{}
	oldEnqueue := enqueueJob
	enqueueJob = func(jobJobName string, q work.Q) error {
		*enqueued = append(*enqueued, q)
		return nil
	}
	t.Cleanup(func() { enqueueJob = oldEnqueue })

	return jobs, enqueued
}

// doRequest runs an authenticated-looking request against a single handler.
func doRequest(t *testing.T, method, path string, body interface{}, h gin.HandlerFunc, params gin.Params) *httptest.ResponseRecorder {
	t.Helper()

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	c.Request = httptest.NewRequest(method, path, &buf)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	// The handlers read the identity from the gin context; a role value is
	// enough for the role checks.
	c.Set(JwtIdentityKey, &types.User{Username: "op", Role: RoleOperator})

	h(c)
	return w
}

func TestCancelIsTerminalAndIdempotent(t *testing.T) {
	jobs, _ := setupData(t)
	job := jobs.add(types.JobEncoding)

	w := doRequest(t, http.MethodPost, "/api/jobs/1/cancel", nil, cancelJobByIDHandler,
		gin.Params{{Key: "id", Value: "1"}})
	if w.Code != http.StatusOK {
		t.Fatalf("cancel status code = %d, want 200", w.Code)
	}
	if got := jobs.statusOf(job.ID); got != types.JobCancelled {
		t.Fatalf("status = %q, want cancelled", got)
	}

	// Cancelling again must succeed and keep the status cancelled.
	w = doRequest(t, http.MethodPost, "/api/jobs/1/cancel", nil, cancelJobByIDHandler,
		gin.Params{{Key: "id", Value: "1"}})
	if w.Code != http.StatusOK {
		t.Fatalf("repeated cancel status code = %d, want 200", w.Code)
	}
	if got := jobs.statusOf(job.ID); got != types.JobCancelled {
		t.Fatalf("status after repeated cancel = %q, want cancelled", got)
	}
}

func TestCancelCompletedJobKeepsStatus(t *testing.T) {
	jobs, _ := setupData(t)
	job := jobs.add(types.JobCompleted)

	w := doRequest(t, http.MethodPost, "/api/jobs/1/cancel", nil, cancelJobByIDHandler,
		gin.Params{{Key: "id", Value: "1"}})
	if w.Code != http.StatusOK {
		t.Fatalf("cancel status code = %d, want 200", w.Code)
	}
	if got := jobs.statusOf(job.ID); got != types.JobCompleted {
		t.Fatalf("status = %q, want completed (unchanged)", got)
	}
}

func TestCancelMissingJobReturns404(t *testing.T) {
	setupData(t)
	w := doRequest(t, http.MethodPost, "/api/jobs/99/cancel", nil, cancelJobByIDHandler,
		gin.Params{{Key: "id", Value: "99"}})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status code = %d, want 404", w.Code)
	}
}

func TestRestartStoppedJobQueues(t *testing.T) {
	for _, from := range []string{types.JobError, types.JobCancelled, types.JobCompleted} {
		t.Run(from, func(t *testing.T) {
			jobs, enqueued := setupData(t)
			job := jobs.add(from)

			w := doRequest(t, http.MethodPost, "/api/jobs/1/restart", nil, restartJobByIDHandler,
				gin.Params{{Key: "id", Value: "1"}})
			if w.Code != http.StatusOK {
				t.Fatalf("restart status code = %d, want 200", w.Code)
			}
			if got := jobs.statusOf(job.ID); got != types.JobQueued {
				t.Fatalf("status = %q, want queued", got)
			}
			if len(*enqueued) != 1 {
				t.Fatalf("enqueued %d messages, want 1", len(*enqueued))
			}
		})
	}
}

func TestRestartRunningJobReturns409(t *testing.T) {
	for _, status := range []string{types.JobQueued, types.JobDownloading, types.JobProbing, types.JobEncoding, types.JobUploading} {
		t.Run(status, func(t *testing.T) {
			jobs, enqueued := setupData(t)
			job := jobs.add(status)

			w := doRequest(t, http.MethodPost, "/api/jobs/1/restart", nil, restartJobByIDHandler,
				gin.Params{{Key: "id", Value: "1"}})
			if w.Code != http.StatusConflict {
				t.Fatalf("restart status code = %d, want 409", w.Code)
			}
			if got := jobs.statusOf(job.ID); got != status {
				t.Fatalf("status = %q, want %q (unchanged)", got, status)
			}
			if len(*enqueued) != 0 {
				t.Fatalf("enqueued %d messages, want 0", len(*enqueued))
			}
		})
	}
}

func TestUpdateAcceptsOnlyLegalTransitions(t *testing.T) {
	cases := []struct {
		from string
		to   string
		want int
	}{
		{types.JobQueued, types.JobDownloading, http.StatusOK},
		{types.JobEncoding, types.JobUploading, http.StatusOK},
		{types.JobEncoding, types.JobError, http.StatusOK},
		{types.JobDownloading, types.JobCompleted, http.StatusConflict},
		{types.JobEncoding, types.JobCompleted, http.StatusConflict},
		{types.JobCancelled, types.JobCompleted, http.StatusConflict},
		{types.JobCompleted, types.JobEncoding, http.StatusConflict},
	}

	for _, tc := range cases {
		t.Run(tc.from+"->"+tc.to, func(t *testing.T) {
			jobs, _ := setupData(t)
			job := jobs.add(tc.from)

			w := doRequest(t, http.MethodPut, "/api/jobs/1", updateRequest{Status: tc.to},
				updateJobByIDHandler, gin.Params{{Key: "id", Value: "1"}})
			if w.Code != tc.want {
				t.Fatalf("status code = %d, want %d", w.Code, tc.want)
			}

			if tc.want == http.StatusOK {
				if got := jobs.statusOf(job.ID); got != tc.to {
					t.Fatalf("status = %q, want %q", got, tc.to)
				}
			} else {
				if got := jobs.statusOf(job.ID); got != tc.from {
					t.Fatalf("status = %q, want %q (unchanged)", got, tc.from)
				}
			}
		})
	}
}

func TestUpdateRejectsUnknownStatus(t *testing.T) {
	jobs, _ := setupData(t)
	job := jobs.add(types.JobQueued)

	w := doRequest(t, http.MethodPut, "/api/jobs/1", updateRequest{Status: "bogus"},
		updateJobByIDHandler, gin.Params{{Key: "id", Value: "1"}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status code = %d, want 400", w.Code)
	}
	if got := jobs.statusOf(job.ID); got != types.JobQueued {
		t.Fatalf("status = %q, want queued", got)
	}
}

func TestUpdateMissingJobReturns404(t *testing.T) {
	setupData(t)
	w := doRequest(t, http.MethodPut, "/api/jobs/99", updateRequest{Status: types.JobDownloading},
		updateJobByIDHandler, gin.Params{{Key: "id", Value: "99"}})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status code = %d, want 404", w.Code)
	}
}
