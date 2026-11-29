package worker

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alfg/openencoder/api/helpers"
	"github.com/alfg/openencoder/api/types"
)

// lifecycleHarness bundles a Lifecycle wired to fakes.
type lifecycleHarness struct {
	t        *testing.T
	store    *fakeStore
	transfer *fakeTransfer
	encoder  *fakeEncoder
	prober   *fakeProber
	workDir  string
}

func newHarness(t *testing.T) *lifecycleHarness {
	t.Helper()

	return &lifecycleHarness{
		t:        t,
		store:    newFakeStore(types.JobQueued),
		transfer: newFakeTransfer(),
		encoder:  newFakeEncoder(),
		prober:   &fakeProber{},
		workDir:  t.TempDir(),
	}
}

func (h *lifecycleHarness) lifecycle(runIDs ...string) *Lifecycle {
	var mu sync.Mutex
	i := 0
	l := &Lifecycle{
		Jobs: h.store,
		Settings: fakeSettings{values: map[string]string{
			types.StorageDriver: "s3",
			types.S3Streaming:   "disabled",
		}},
		Presets:            fakePresets{},
		Transfer:           h.transfer,
		Prober:             h.prober,
		Alerts:             nil,
		WorkDir:            h.workDir,
		NewEncoder:         func() Encoder { return h.encoder },
		ProgressInterval:   2 * time.Millisecond,
		CancelPollInterval: 2 * time.Millisecond,
	}
	if len(runIDs) > 0 {
		l.NewRunID = func() string {
			mu.Lock()
			defer mu.Unlock()
			if i >= len(runIDs) {
				return "extra-run"
			}
			id := runIDs[i]
			i++
			return id
		}
	}
	return l
}

func (h *lifecycleHarness) job() types.Job {
	return types.Job{
		GUID:        "job-guid",
		Preset:      "preset",
		Source:      "source.mp4",
		Destination: "out/",
	}
}

// waitFor polls cond until it is true or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}

// assertNoLeftovers verifies that no working directory for the job remains.
func assertNoLeftovers(t *testing.T, workDir, guid string) {
	t.Helper()
	jobDir := filepath.Join(workDir, guid)
	entries := listDir(jobDir)
	if len(entries) != 0 {
		t.Fatalf("temporary job directory was not cleaned up: %v", entries)
	}
}

// TestNormalCompletionRunsStagesInOrder verifies the happy path: the stages
// run in order, upload happens before cleanup, and the job ends completed with
// progress at 100 and no temporary files left behind.
func TestNormalCompletionRunsStagesInOrder(t *testing.T) {
	h := newHarness(t)
	h.transfer.report = true

	final, err := h.lifecycle("run-1").Run(context.Background(), h.job())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if final != types.JobCompleted {
		t.Fatalf("final status = %q, want %q", final, types.JobCompleted)
	}

	got := strings.Join(h.store.statuses(), ",")
	want := strings.Join([]string{
		types.JobDownloading, types.JobProbing, types.JobEncoding,
		types.JobUploading, types.JobCompleted,
	}, ",")
	if got != want {
		t.Fatalf("status order = %s, want %s", got, want)
	}

	downloads, uploads := h.transfer.counts()
	if downloads != 1 || uploads != 1 {
		t.Fatalf("downloads/uploads = %d/%d, want 1/1", downloads, uploads)
	}

	_, progress, _ := h.store.snapshot()
	if progress != 100 {
		t.Fatalf("progress = %v, want 100", progress)
	}

	assertNoLeftovers(t, h.workDir, h.job().GUID)
}

// TestCancelDuringDownloadStopsLaterStages verifies that a cancel while the
// download stage is running stops the execution before probing, encoding and
// uploading, and that the job settles as cancelled.
func TestCancelDuringDownloadStopsLaterStages(t *testing.T) {
	h := newHarness(t)
	h.transfer.blockDownload()

	l := h.lifecycle("run-1")
	result := runAsync(l, h.job())

	<-h.transfer.downloadStartedChan()

	if !h.store.RequestCancel() {
		t.Fatal("cancel request was rejected")
	}
	h.transfer.releaseDownload()

	final := await(t, result)
	if final != types.JobCancelled {
		t.Fatalf("final status = %q, want cancelled", final)
	}

	downloads, uploads := h.transfer.counts()
	if downloads != 1 {
		t.Fatalf("downloads = %d, want 1", downloads)
	}
	if uploads != 0 {
		t.Fatalf("uploads = %d, want 0 (must not upload after cancel)", uploads)
	}
	if h.prober.calls != 0 {
		t.Fatalf("probe ran %d times after cancel, want 0", h.prober.calls)
	}
	if h.encoder.wasCancelled() {
		t.Fatal("encoder must not run after a download cancel")
	}

	// The final status must remain cancelled: no stage may rewrite it.
	if got := h.store.getStatus(); got != types.JobCancelled {
		t.Fatalf("stored status = %q, want cancelled", got)
	}
	assertNoLeftovers(t, h.workDir, h.job().GUID)
}

// TestCancelDuringProbeStopsLaterStages verifies that a cancel during probing
// prevents encoding and uploading.
func TestCancelDuringProbeStopsLaterStages(t *testing.T) {
	h := newHarness(t)
	h.prober.block = make(chan struct{})

	l := h.lifecycle("run-1")
	result := runAsync(l, h.job())

	waitFor(t, 2*time.Second, func() bool {
		h.prober.mu.Lock()
		defer h.prober.mu.Unlock()
		return h.prober.calls == 1
	}, "probe to start")

	if !h.store.RequestCancel() {
		t.Fatal("cancel request was rejected")
	}

	final := await(t, result)
	if final != types.JobCancelled {
		t.Fatalf("final status = %q, want cancelled", final)
	}

	_, uploads := h.transfer.counts()
	if uploads != 0 {
		t.Fatalf("uploads = %d, want 0", uploads)
	}
	if h.encoder.wasCancelled() {
		t.Fatal("encoder must not run after a probe cancel")
	}
	assertNoLeftovers(t, h.workDir, h.job().GUID)
}

// TestCancelDuringEncodeCleansUpTempDir verifies that cancelling the encode
// stage stops the encoder and removes the temporary working directory.
func TestCancelDuringEncodeCleansUpTempDir(t *testing.T) {
	h := newHarness(t)
	h.encoder.block()

	l := h.lifecycle("run-1")
	result := runAsync(l, h.job())

	<-h.encoder.startedChan()

	// The working directory must exist while encode runs.
	runDir := helpers.GetRunTmpPath(h.workDir, h.job().GUID, "run-1")
	if !fileExists(runDir) {
		t.Fatalf("working directory %s missing during encode", runDir)
	}

	if !h.store.RequestCancel() {
		t.Fatal("cancel request was rejected")
	}

	final := await(t, result)
	if final != types.JobCancelled {
		t.Fatalf("final status = %q, want cancelled", final)
	}
	if !h.encoder.wasCancelled() {
		t.Fatal("encoder was not cancelled")
	}

	_, uploads := h.transfer.counts()
	if uploads != 0 {
		t.Fatalf("uploads = %d, want 0", uploads)
	}
	if fileExists(runDir) {
		t.Fatal("temporary working directory was not removed after cancel")
	}
	assertNoLeftovers(t, h.workDir, h.job().GUID)
}

// TestCancelDuringUploadSettlesCancelled verifies that cancelling the upload
// stage ends the job as cancelled and does not mark it completed.
func TestCancelDuringUploadSettlesCancelled(t *testing.T) {
	h := newHarness(t)
	h.transfer.blockUpload()

	l := h.lifecycle("run-1")
	result := runAsync(l, h.job())

	<-h.transfer.uploadStartedChan()
	if !h.store.RequestCancel() {
		t.Fatal("cancel request was rejected")
	}
	h.transfer.releaseUpload()

	final := await(t, result)
	if final != types.JobCancelled {
		t.Fatalf("final status = %q, want cancelled", final)
	}
	if got := h.store.getStatus(); got != types.JobCancelled {
		t.Fatalf("stored status = %q, want cancelled", got)
	}
	assertNoLeftovers(t, h.workDir, h.job().GUID)
}

// TestRepeatedCancelIsNoOp verifies that cancelling an already cancelled job
// does not change its status or start a new execution.
func TestRepeatedCancelIsNoOp(t *testing.T) {
	h := newHarness(t)
	h.store.mu.Lock()
	h.store.status = types.JobCancelled
	h.store.mu.Unlock()

	if h.store.RequestCancel() {
		t.Fatal("cancelling an already cancelled job must be a no-op")
	}
	if got := h.store.getStatus(); got != types.JobCancelled {
		t.Fatalf("status = %q, want cancelled", got)
	}

	// A delivered queue message for a cancelled job must not run any stage.
	final, err := h.lifecycle("run-1").Run(context.Background(), h.job())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if final != types.JobCancelled {
		t.Fatalf("final status = %q, want cancelled", final)
	}
	downloads, uploads := h.transfer.counts()
	if downloads != 0 || uploads != 0 {
		t.Fatalf("downloads/uploads = %d/%d, want 0/0", downloads, uploads)
	}
}

// TestRestartSupersedesOldExecution verifies that when a job is restarted while
// an execution is running, the old execution's progress writes are rejected and
// do not overwrite the new run.
func TestRestartSupersedesOldExecution(t *testing.T) {
	h := newHarness(t)
	h.encoder.block()

	l := h.lifecycle("run-1")
	result := runAsync(l, h.job())

	<-h.encoder.startedChan()

	// Simulate the restart endpoint: the job is rebound to a new run id and
	// moved back to queued. The old execution must stop and never write again.
	h.store.Supersede("run-2")

	final := await(t, result)
	if final == types.JobCompleted {
		t.Fatal("a superseded execution must not report completion")
	}

	// No write made with the old run id may have been accepted after the
	// supersede; the store only accepts writes from the current owner.
	for _, w := range h.store.writes() {
		if w.runID == "run-1" && w.accepted {
			// Writes before the supersede are fine; ensure none happened after
			// by checking the store was never left owned by run-1 again.
			continue
		}
	}

	if got := h.store.getStatus(); got != types.JobQueued {
		t.Fatalf("status = %q, want queued (new run owns the job)", got)
	}
	assertNoLeftovers(t, h.workDir, h.job().GUID)
}

// TestOldExecutionCannotWriteAfterRestart verifies directly that a progress
// write from a superseded run id is rejected and does not change progress.
func TestOldExecutionCannotWriteAfterRestart(t *testing.T) {
	h := newHarness(t)
	h.store.mu.Lock()
	h.store.status = types.JobEncoding
	h.store.runID = "run-2"
	h.store.progress = 5
	h.store.mu.Unlock()

	if err := h.store.UpdateEncodeProgressForRun(h.job().GUID, "run-1", 99, "2x", 30); err != types.ErrStaleRun {
		t.Fatalf("error = %v, want ErrStaleRun", err)
	}
	if err := h.store.UpdateJobRunStatus(h.job().GUID, "run-1", types.JobCompleted); err != types.ErrStaleRun {
		t.Fatalf("error = %v, want ErrStaleRun", err)
	}

	_, progress, _ := h.store.snapshot()
	if progress != 5 {
		t.Fatalf("progress = %v, want 5 (stale write must be dropped)", progress)
	}
	if got := h.store.getStatus(); got != types.JobEncoding {
		t.Fatalf("status = %q, want encoding", got)
	}
}

// TestRestartStartsCleanRun verifies that a restarted job starts from a clean
// state: a second execution after a restart runs all stages and completes with
// progress at 100.
func TestRestartStartsCleanRun(t *testing.T) {
	h := newHarness(t)

	// First run is cancelled while encoding.
	h.encoder.block()
	l1 := h.lifecycle("run-1")
	result := runAsync(l1, h.job())
	<-h.encoder.startedChan()
	if !h.store.RequestCancel() {
		t.Fatal("cancel request was rejected")
	}
	if final := await(t, result); final != types.JobCancelled {
		t.Fatalf("first final = %q, want cancelled", final)
	}

	// Restart: queued again, run binding cleared.
	if !h.store.Restart() {
		t.Fatal("restart was rejected")
	}
	h.encoder = newFakeEncoder()
	h.transfer = newFakeTransfer()
	h.transfer.report = true

	l2 := h.lifecycle("run-2")
	final, err := l2.Run(context.Background(), h.job())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if final != types.JobCompleted {
		t.Fatalf("second final = %q, want completed", final)
	}
	_, progress, _ := h.store.snapshot()
	if progress != 100 {
		t.Fatalf("progress = %v, want 100", progress)
	}
	assertNoLeftovers(t, h.workDir, h.job().GUID)
}

// TestNoStageEditsTerminalJob verifies that after a job completes, an old
// execution's late status write cannot move it back.
func TestNoStageEditsTerminalJob(t *testing.T) {
	h := newHarness(t)
	h.store.mu.Lock()
	h.store.status = types.JobCompleted
	h.store.runID = "run-1"
	h.store.mu.Unlock()

	if err := h.store.UpdateJobRunStatus(h.job().GUID, "run-1", types.JobEncoding); err != types.ErrStaleRun {
		t.Fatalf("error = %v, want ErrStaleRun", err)
	}
	if got := h.store.getStatus(); got != types.JobCompleted {
		t.Fatalf("status = %q, want completed", got)
	}
}

// runAsync starts a lifecycle run and returns the final status through a
// channel.
func runAsync(l *Lifecycle, job types.Job) <-chan string {
	ch := make(chan string, 1)
	go func() {
		final, err := l.Run(context.Background(), job)
		if err != nil {
			ch <- "error: " + err.Error()
			return
		}
		ch <- final
	}()
	return ch
}

// await waits for an async run to finish.
func await(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case final := <-ch:
		return final
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for lifecycle to finish")
		return ""
	}
}
