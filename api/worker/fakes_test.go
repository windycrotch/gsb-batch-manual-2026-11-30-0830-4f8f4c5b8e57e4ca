package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"database/sql"
	"io/ioutil"

	"github.com/alfg/openencoder/api/encoder"
	"github.com/alfg/openencoder/api/types"
)

// fakeStore is an in-memory implementation of the job persistence that
// reproduces the SQL guard semantics of api/data/job_runs.go:
//
//   - an execution owns a job through its run id,
//   - every write is conditional on the run id and on the job not being
//     terminal,
//   - a cancel request moves the job to 'cancelled' immediately,
//   - finishing prefers 'cancelled' over the requested status.
//
// It is intentionally conservative: anything the real SQL would reject is
// rejected here as well.
type fakeStore struct {
	mu sync.Mutex

	status          string
	runID           string
	cancelRequested bool
	progress        float64
	speed           string
	fps             float64
	probe           string
	options         string

	// statusLog records every accepted status transition in order.
	statusLog []string

	// writeLog records every progress write attempt and whether it was
	// accepted. It lets tests assert that stale executions never write.
	writeLog []progressWrite

	job types.Job
}

type progressWrite struct {
	runID    string
	progress float64
	accepted bool
}

func newFakeStore(status string) *fakeStore {
	return &fakeStore{
		status: status,
		job: types.Job{
			GUID:        "job-guid",
			Preset:      "preset",
			Source:      "source.mp4",
			Destination: "out/",
			Encode:      types.Encode{EncodeID: 1},
		},
	}
}

func (s *fakeStore) setCancelRequested(v bool) {
	s.mu.Lock()
	s.cancelRequested = v
	s.mu.Unlock()
}

func (s *fakeStore) GetJobRunStateByGUID(guid string) (*types.JobRunState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &types.JobRunState{
		GUID:            guid,
		Status:          s.status,
		RunID:           types.NullString{NullString: sqlNullString(s.runID)},
		CancelRequested: s.cancelRequested,
	}, nil
}

func (s *fakeStore) ClaimJobRun(guid string, runID string) (*types.JobRunState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.runID != "" || s.cancelRequested || types.IsTerminalStatus(s.status) {
		return &types.JobRunState{
			GUID:            guid,
			Status:          s.status,
			RunID:           types.NullString{NullString: sqlNullString(s.runID)},
			CancelRequested: s.cancelRequested,
		}, false, nil
	}

	s.runID = runID
	s.progress = 0
	s.speed = ""
	s.fps = 0
	state := &types.JobRunState{
		GUID:   guid,
		Status: s.status,
		RunID:  types.NullString{NullString: sqlNullString(runID)},
	}
	return state, true, nil
}

func (s *fakeStore) UpdateJobRunStatus(guid string, runID string, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owns(runID) {
		return types.ErrStaleRun
	}
	s.status = status
	s.statusLog = append(s.statusLog, status)
	return nil
}

func (s *fakeStore) UpdateEncodeProbeForRun(guid string, runID string, jsonString string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owns(runID) {
		return types.ErrStaleRun
	}
	s.probe = jsonString
	return nil
}

func (s *fakeStore) UpdateEncodeOptionsForRun(guid string, runID string, options string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owns(runID) {
		return types.ErrStaleRun
	}
	s.options = options
	return nil
}

func (s *fakeStore) UpdateEncodeProgressForRun(guid string, runID string, progress float64, speed string, fps float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owns(runID) {
		s.writeLog = append(s.writeLog, progressWrite{runID: runID, progress: progress, accepted: false})
		return types.ErrStaleRun
	}
	s.progress = progress
	s.speed = speed
	s.fps = fps
	s.writeLog = append(s.writeLog, progressWrite{runID: runID, progress: progress, accepted: true})
	return nil
}

func (s *fakeStore) UpdateTransferProgressForRun(guid string, runID string, progress float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owns(runID) {
		s.writeLog = append(s.writeLog, progressWrite{runID: runID, progress: progress, accepted: false})
		return types.ErrStaleRun
	}
	s.progress = progress
	s.writeLog = append(s.writeLog, progressWrite{runID: runID, progress: progress, accepted: true})
	return nil
}

func (s *fakeStore) FinishJobRun(guid string, runID string, status string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owns(runID) {
		return s.status, types.ErrStaleRun
	}
	final := status
	if s.status == types.JobCancelled || s.cancelRequested {
		final = types.JobCancelled
	}
	s.status = final
	s.statusLog = append(s.statusLog, final)
	s.runID = ""
	s.cancelRequested = false
	return final, nil
}

func (s *fakeStore) ReleaseJobRun(guid string, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runID == runID {
		s.runID = ""
		s.cancelRequested = false
	}
	return nil
}

// owns reports whether runID still owns a live job.
func (s *fakeStore) owns(runID string) bool {
	return s.runID == runID && !types.IsTerminalStatus(s.status)
}

// Status helpers used by tests.

func (s *fakeStore) getStatus() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *fakeStore) statuses() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.statusLog...)
}

func (s *fakeStore) writes() []progressWrite {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]progressWrite(nil), s.writeLog...)
}

func (s *fakeStore) snapshot() (string, float64, float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, s.progress, s.fps
}

// RequestCancel simulates the operator cancel endpoint.
func (s *fakeStore) RequestCancel() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if types.IsTerminalStatus(s.status) {
		return false
	}
	s.status = types.JobCancelled
	s.cancelRequested = true
	s.statusLog = append(s.statusLog, types.JobCancelled)
	return true
}

// Restart simulates the restart endpoint for a stopped job.
func (s *fakeStore) Restart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !types.CanRestart(s.status) {
		return false
	}
	s.status = types.JobQueued
	s.runID = ""
	s.cancelRequested = false
	s.progress = 0
	s.statusLog = append(s.statusLog, types.JobQueued)
	return true
}

// Supersede simulates a restart winning the race while an execution runs: the
// run binding is replaced so the old execution's writes are rejected.
func (s *fakeStore) Supersede(newRunID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runID = newRunID
	s.status = types.JobQueued
	s.cancelRequested = false
	s.statusLog = append(s.statusLog, types.JobQueued)
}

// fakeTransfer records calls and coordinates with the test.
type fakeTransfer struct {
	mu sync.Mutex

	downloads int
	uploads   int
	report    bool

	// blockDownload, when set, is closed by the test to release a download.
	downloadStarted chan struct{}
	downloadRelease chan struct{}

	// blockUpload behaves the same for uploads.
	uploadStarted chan struct{}
	uploadRelease chan struct{}

	// downloadErr / uploadErr force a stage failure.
	downloadErr error
	uploadErr   error
}

func newFakeTransfer() *fakeTransfer {
	return &fakeTransfer{}
}

// blockDownload makes the next download wait for releaseDownload before it
// returns. Call it before starting the lifecycle.
func (t *fakeTransfer) blockDownload() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.downloadStarted = make(chan struct{})
	t.downloadRelease = make(chan struct{})
}

func (t *fakeTransfer) downloadStartedChan() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.downloadStarted
}

func (t *fakeTransfer) releaseDownload() {
	t.mu.Lock()
	ch := t.downloadRelease
	t.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

// blockUpload makes the next upload wait for releaseUpload before it returns.
func (t *fakeTransfer) blockUpload() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.uploadStarted = make(chan struct{})
	t.uploadRelease = make(chan struct{})
}

func (t *fakeTransfer) uploadStartedChan() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.uploadStarted
}

func (t *fakeTransfer) releaseUpload() {
	t.mu.Lock()
	ch := t.uploadRelease
	t.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (t *fakeTransfer) Download(ctx context.Context, job types.Job, report func(float64)) error {
	t.mu.Lock()
	t.downloads++
	block := t.downloadStarted
	release := t.downloadRelease
	t.downloadStarted = nil
	reporting := t.report
	err := t.downloadErr
	t.mu.Unlock()

	if block != nil {
		close(block)
	}
	if report != nil && reporting {
		report(50)
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	if report != nil && reporting {
		report(100)
	}
	return ctx.Err()
}

func (t *fakeTransfer) Upload(ctx context.Context, job types.Job, report func(float64)) error {
	t.mu.Lock()
	t.uploads++
	block := t.uploadStarted
	release := t.uploadRelease
	t.uploadStarted = nil
	reporting := t.report
	err := t.uploadErr
	t.mu.Unlock()

	if block != nil {
		close(block)
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	if report != nil && reporting {
		report(100)
	}
	return ctx.Err()
}

func (t *fakeTransfer) GetPresignedURL(job types.Job) (string, error) {
	return job.Source, nil
}

func (t *fakeTransfer) counts() (int, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.downloads, t.uploads
}

// fakeEncoder simulates ffmpeg. It can block until the test releases it.
type fakeEncoder struct {
	mu sync.Mutex

	frame int
	speed string
	fps   float64

	started chan struct{}
	release chan struct{}

	cancelled bool
	err       error
}

func newFakeEncoder() *fakeEncoder {
	return &fakeEncoder{speed: "1.0x", fps: 24}
}

// block makes the next Run wait for release before it returns.
func (e *fakeEncoder) block() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.started = make(chan struct{})
	e.release = make(chan struct{})
}

// startedChan returns the channel closed when Run begins. It is a safe accessor
// for tests that used to read the started field directly.
func (e *fakeEncoder) startedChan() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.started
}

func (e *fakeEncoder) releaseRun() {
	e.mu.Lock()
	ch := e.release
	e.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (e *fakeEncoder) Run(ctx context.Context, input, output, data string) error {
	e.mu.Lock()
	started := e.started
	release := e.release
	e.mu.Unlock()

	if started != nil {
		close(started)
		e.mu.Lock()
		e.started = nil
		e.mu.Unlock()
	}

	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			e.mu.Lock()
			e.cancelled = true
			e.mu.Unlock()
			return encoder.ErrCancelled
		}
	}
	if err := ctx.Err(); err != nil {
		e.mu.Lock()
		e.cancelled = true
		e.mu.Unlock()
		return encoder.ErrCancelled
	}

	e.mu.Lock()
	err := e.err
	e.frame = 100
	e.mu.Unlock()
	return err
}

func (e *fakeEncoder) ProgressSnapshot() encoder.Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return encoder.Snapshot{Frame: e.frame, Speed: e.speed, FPS: e.fps}
}

func (e *fakeEncoder) Done() {}

func (e *fakeEncoder) wasCancelled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cancelled
}

// fakeProber returns a fixed probe with a frame count.
type fakeProber struct {
	mu    sync.Mutex
	calls int
	block chan struct{}
	err   error
}

func (p *fakeProber) Run(ctx context.Context, input string) (*encoder.FFProbeResponse, error) {
	p.mu.Lock()
	p.calls++
	block := p.block
	err := p.err
	p.mu.Unlock()

	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	return encoder.NewFFProbeResponse(encoder.Stream{NbFrames: "100"}), nil
}

// fakeSettings and fakePresets are trivial fixed stores.
type fakeSettings struct {
	values map[string]string
}

func (s fakeSettings) GetSetting(key string) (*types.Setting, error) {
	v, ok := s.values[key]
	if !ok {
		return nil, errors.New("setting not found")
	}
	return &types.Setting{Value: v}, nil
}

func (s fakeSettings) GetSettings() []types.Setting {
	var out []types.Setting
	for k, v := range s.values {
		out = append(out, types.Setting{SettingsOption: types.SettingsOption{Name: k}, Value: v})
	}
	return out
}

type fakePresets struct{}

func (fakePresets) GetPresetByName(name string) (*types.Preset, error) {
	return &types.Preset{Name: name, Output: "out.mp4", Data: `{"raw":["-y"]}`}, nil
}

// sqlNullString builds the sql.NullString used by types.NullString.
func sqlNullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// fileExists reports whether a path exists, used by cleanup assertions.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// listDir returns the entries of a directory, or nil when it does not exist.
func listDir(dir string) []string {
	entries, err := ioutil.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		names = append(names, filepath.Join(dir, e.Name()))
	}
	return names
}
