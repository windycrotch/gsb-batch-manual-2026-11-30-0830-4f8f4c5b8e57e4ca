// Copyright (c) 2022-2023 https://rasbora.openseawave.com
//
// This file is part of Rasbora Distributed Video Transcoding
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package videotranscoder

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"openseawave.com/rasbora/internal/config"
	"openseawave.com/rasbora/internal/data"
	"openseawave.com/rasbora/internal/database"
	"openseawave.com/rasbora/internal/filesystem"
	"openseawave.com/rasbora/internal/logger"
)

// fakeConfigManager implements config.Interface with an in-memory map. It
// avoids any external dependency so tests exercise the real call paths.
type fakeConfigManager struct {
	values map[string]interface{}
}

func (f *fakeConfigManager) GetIntSlice(key string) []int {
	if v, ok := f.values[key].([]int); ok {
		return v
	}
	return []int{}
}

func (f *fakeConfigManager) GetStringSlice(key string) []string {
	if v, ok := f.values[key].([]string); ok {
		return v
	}
	return []string{}
}

func (f *fakeConfigManager) GetString(key string) string {
	if v, ok := f.values[key].(string); ok {
		return v
	}
	return ""
}

func (f *fakeConfigManager) GetBool(key string) bool {
	if v, ok := f.values[key].(bool); ok {
		return v
	}
	return false
}

func (f *fakeConfigManager) GetInt(key string) int {
	if v, ok := f.values[key].(int); ok {
		return v
	}
	return 0
}

// fakeQueue is an in-memory database.Interface used by tests. It exercises the
// real engine code paths while allowing deterministic retry counting.
type fakeQueue struct {
	mu           sync.Mutex
	queues       map[string][]data.Queueable
	retries      map[string]map[string]int
	failedItems  map[string][]data.Queueable
	finishedItem []data.Queueable
	enqueueErr   error
}

func newFakeQueue() *fakeQueue {
	return &fakeQueue{
		queues:      map[string][]data.Queueable{},
		retries:     map[string]map[string]int{},
		failedItems: map[string][]data.Queueable{},
	}
}

func (f *fakeQueue) SendHeartbeat(string, string) error              { return nil }
func (f *fakeQueue) Processing(string, map[string]interface{}) error { return nil }
func (f *fakeQueue) SendSystemRadarScannerData(map[string]interface{}) error {
	return nil
}
func (f *fakeQueue) SendLogsToDatabase(map[string]interface{}) error { return nil }

func (f *fakeQueue) Enqueue(queueName string, item data.Queueable) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.enqueueErr != nil {
		return f.enqueueErr
	}

	if _, ok := f.retries[queueName]; !ok {
		f.retries[queueName] = map[string]int{}
	}
	f.retries[queueName][item.ID]++

	f.queues[queueName] = append(f.queues[queueName], item)
	return nil
}

func (f *fakeQueue) Dequeue(queueName, workerId string) (data.Queueable, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	items := f.queues[queueName]
	if len(items) == 0 {
		return data.Queueable{}, io.EOF
	}

	item := items[0]
	f.queues[queueName] = items[1:]
	return item, nil
}

func (f *fakeQueue) Failed(queueName string, item data.Queueable, err error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failedItems[queueName] = append(f.failedItems[queueName], item)
	return nil
}

func (f *fakeQueue) Finished(queueName string, item data.Queueable) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finishedItem = append(f.finishedItem, item)
	return nil
}

func (f *fakeQueue) TotalRetry(queueName string, item data.Queueable) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if retries, ok := f.retries[queueName]; ok {
		return retries[item.ID]
	}
	return 0
}

func (f *fakeQueue) queued(queueName string) []data.Queueable {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]data.Queueable{}, f.queues[queueName]...)
}

func (f *fakeQueue) failed(queueName string) []data.Queueable {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]data.Queueable{}, f.failedItems[queueName]...)
}

// fakeFileManager implements filesystem.Interface using the real local file
// system, so the temporary-file lifecycle is verified against real files.
type fakeFileManager struct {
	putErr error
}

func (f *fakeFileManager) RemoveFile(file data.File) error { return os.Remove(file.FullPath()) }
func (f *fakeFileManager) RemoveAll(path data.File) error  { return os.RemoveAll(path.FullPath()) }
func (f *fakeFileManager) GetFile(file data.File, saveAt data.File) error {
	in, err := os.Open(file.FullPath())
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(saveAt.FullPath())
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, in)
	return err
}
func (f *fakeFileManager) PutFile(file data.File, saveAt data.File) error {
	if f.putErr != nil {
		return f.putErr
	}
	if err := os.MkdirAll(saveAt.FilePath, 0o755); err != nil {
		return err
	}
	return os.Rename(file.FullPath(), saveAt.FullPath())
}

func newTestLogger(t *testing.T) *logger.Logger {
	t.Helper()
	var sink io.Writer = io.Discard
	return logger.NewWithConfig(logger.Options{
		Output: []data.LoggerOutputConfig{
			{OutputType: data.BufferLoggerOutputType, OutputWriter: sink},
		},
		Level: []int{logger.ERROR, logger.INFO, logger.SUCCESS, logger.WARN, logger.DEBUG},
	})
}

type testEnv struct {
	engine      *FfmpegTranscoderEngine
	queue       *fakeQueue
	workPath    string
	logPath     string
	outputPath  string
	taskPayload data.Task
}

func newTestEnv(t *testing.T, fileSystemType data.FileSystemType, putErr error) *testEnv {
	t.Helper()

	base := t.TempDir()
	workPath := filepath.Join(base, "workspace")
	logPath := filepath.Join(base, "processing-logs")
	outputPath := filepath.Join(base, "output-videos")

	cfg := config.New(&fakeConfigManager{values: map[string]interface{}{
		"Filesystem.Type": data.LocalFileSystemType.String(),
		"Filesystem.LocalStorage.Folders.TemporaryWorkingPath":     workPath,
		"Filesystem.LocalStorage.Folders.TranscoderProcessingLogs": logPath,
		"Filesystem.LocalStorage.Folders.TranscoderOutputVideos":   outputPath,
		"Components.VideoTranscoding.MakeAsFailedAfterRetry":       2,
		"Components.VideoTranscoding.Engine.Ffmpeg.Handlers":       []string{"rasbora:/default.handler"},
	}})

	queue := newFakeQueue()
	env := &testEnv{
		queue:      queue,
		workPath:   workPath,
		logPath:    logPath,
		outputPath: outputPath,
	}

	env.engine = &FfmpegTranscoderEngine{
		Config:                   cfg,
		Logger:                   newTestLogger(t),
		Database:                 database.New(queue),
		FileSystem:               filesystem.NewFileSystem(&fakeFileManager{putErr: putErr}),
		_videoTranscoderQueue:    "video_transcoder",
		_callbackManagerQueue:    "callback_manager",
		_videoTranscoderWorkerID: "test-worker",
	}

	return env
}

// sampleTask builds a task whose input file is a real local file.
func sampleTask(t *testing.T, base string, fileSystemType data.FileSystemType) data.Task {
	t.Helper()

	inputDir := filepath.Join(base, "source")
	if err := os.MkdirAll(inputDir, 0o755); err != nil {
		t.Fatalf("cannot create source dir: %v", err)
	}
	inputName := "input.mp4"
	if err := os.WriteFile(filepath.Join(inputDir, inputName), []byte("not-a-real-video"), 0o644); err != nil {
		t.Fatalf("cannot write input file: %v", err)
	}

	task := data.Task{
		ID:       "task-1",
		Label:    "test-task",
		Priority: floatPtr(1),
	}
	task.Callback.URL = "http://127.0.0.1/callback"
	task.Callback.Data = map[string]interface{}{"foo": "bar"}
	task.VideoTranscoder.InputVideo.FileSystem = fileSystemType
	task.VideoTranscoder.InputVideo.FileName = inputName
	task.VideoTranscoder.InputVideo.FilePath = inputDir
	task.VideoTranscoder.Output.Handler = "rasbora:/default.handler"
	task.VideoTranscoder.Output.Container = ".mp4"
	task.VideoTranscoder.Output.Args = []map[string]interface{}{
		{"quality": "720p", "fps": "30", "scale": "1280:720", "video_source": "0:v", "audio_source": "0:a", "profile": "main", "ba": "128k", "ca": "aac", "bv": "2M", "cv": "libx264"},
	}

	return task
}

func floatPtr(f float64) *float64 { return &f }

// TestCleanAndPrepareForNextTaskToleratesMissingObjects verifies cleanup does
// not panic when the task failed before any temporary object was created.
func TestCleanAndPrepareForNextTaskToleratesMissingObjects(t *testing.T) {
	env := newTestEnv(t, data.LocalFileSystemType, nil)

	// no temporary objects created at all
	env.engine._queueable = &data.Queueable{ID: "task-x"}

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("cleanup panicked with nil temporary objects: %v", r)
		}
	}()

	env.engine._cleanAndPrepareForNextTask()
}

// TestFailedTaskBeforeProcessingLogCreatedDoesNotPanic verifies that a task
// failing during preparation (before the log file exists) survives the failure
// handler and still cleans up / re-queues correctly.
func TestFailedTaskBeforeProcessingLogCreatedDoesNotPanic(t *testing.T) {
	env := newTestEnv(t, data.LocalFileSystemType, nil)

	task := sampleTask(t, t.TempDir(), data.LocalFileSystemType)
	task.VideoTranscoder.InputVideo.FilePath = filepath.Join(t.TempDir(), "does-not-exist")
	task.VideoTranscoder.InputVideo.FileName = "missing.mp4"

	payload, err := json.Marshal(task)
	if err != nil {
		t.Fatalf("cannot marshal task: %v", err)
	}

	var qp data.Queueable
	if err := json.Unmarshal(payload, &qp.Payload); err != nil {
		t.Fatalf("cannot unmarshal task payload: %v", err)
	}
	qp.ID = task.ID

	env.engine._queueable = &qp
	env.engine._resetTaskState()

	// simulate the log file never being created (preparation failed early)
	env.engine._temporaryProcessingLogFile = nil
	env.engine._temporaryOutputVideoFiles = nil
	env.engine._temporaryInputVideoFile = nil

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("failed task handling panicked: %v", r)
		}
	}()

	env.engine._failedTask(io.EOF)

	// first failure is below the retry limit, so the task is re-queued once
	if got := len(env.queue.queued("video_transcoder")); got != 1 {
		t.Fatalf("expected task to be re-queued once, got %d", got)
	}
	if got := len(env.queue.failed("video_transcoder")); got != 0 {
		t.Fatalf("expected task not to be marked failed yet, got %d", got)
	}
}

// TestFailedTaskCleansTemporaryFilesBeforeRetry verifies temporary input,
// output and log files are removed before a retry is scheduled.
func TestFailedTaskCleansTemporaryFilesBeforeRetry(t *testing.T) {
	env := newTestEnv(t, data.LocalFileSystemType, nil)

	if err := os.MkdirAll(env.workPath, 0o755); err != nil {
		t.Fatalf("cannot create work path: %v", err)
	}

	temporaryInput := data.File{FileName: "task-1_input.mp4", FilePath: env.workPath}
	temporaryOutput := data.File{FileName: "task-1_720p.mp4", FilePath: env.workPath}
	temporaryLog := data.File{FileName: "task-1.log", FilePath: env.workPath}
	outputs := []data.File{temporaryOutput}

	for _, f := range []data.File{temporaryInput, temporaryOutput, temporaryLog} {
		if err := os.WriteFile(f.FullPath(), []byte("temporary"), 0o644); err != nil {
			t.Fatalf("cannot create temporary file %v: %v", f.FullPath(), err)
		}
	}

	task := sampleTask(t, t.TempDir(), data.LocalFileSystemType)
	env.engine._queueable = &data.Queueable{ID: task.ID, Payload: task}
	env.engine._taskPayload = &task
	env.engine._temporaryWorkingPath = env.workPath
	env.engine._temporaryInputVideoFile = &temporaryInput
	env.engine._temporaryOutputVideoFiles = &outputs
	env.engine._temporaryProcessingLogFile = &temporaryLog

	env.engine._failedTask(io.EOF)

	for _, f := range []data.File{temporaryInput, temporaryOutput, temporaryLog} {
		if _, err := os.Stat(f.FullPath()); !os.IsNotExist(err) {
			t.Errorf("temporary file %v still exists after failure", f.FullPath())
		}
	}
	// the shared working directory may legitimately remain, but no per-task
	// artifact from this attempt may be left behind.
	if entries, err := os.ReadDir(env.workPath); err == nil {
		for _, entry := range entries {
			t.Errorf("temporary artifact left behind in working path: %v", entry.Name())
		}
	}
}

// TestFailedTaskExhaustedRetriesCreatesSingleCallbackWithLogAndCleans verifies
// the terminal failure path: one callback containing the processing log
// location and failure reason, task marked failed, temporary files removed.
func TestFailedTaskExhaustedRetriesCreatesSingleCallbackWithLogAndCleans(t *testing.T) {
	env := newTestEnv(t, data.LocalFileSystemType, nil)

	task := sampleTask(t, t.TempDir(), data.LocalFileSystemType)
	env.engine._queueable = &data.Queueable{ID: task.ID, Payload: task}
	env.engine._taskPayload = &task

	if err := os.MkdirAll(env.workPath, 0o755); err != nil {
		t.Fatalf("cannot create work path: %v", err)
	}
	temporaryLog := data.File{FileName: "task-1.log", FilePath: env.workPath}
	if err := os.WriteFile(temporaryLog.FullPath(), []byte("ffmpeg failed"), 0o644); err != nil {
		t.Fatalf("cannot create temporary log: %v", err)
	}
	temporaryInput := data.File{FileName: "task-1_input.mp4", FilePath: env.workPath}
	if err := os.WriteFile(temporaryInput.FullPath(), []byte("input"), 0o644); err != nil {
		t.Fatalf("cannot create temporary input: %v", err)
	}

	env.engine._temporaryProcessingLogFile = &temporaryLog
	env.engine._temporaryInputVideoFile = &temporaryInput
	env.engine._temporaryWorkingPath = env.workPath

	// pre-seed retries to the limit (2)
	env.queue.retries["video_transcoder"] = map[string]int{task.ID: 2}

	failureReason := "ffmpeg exited with error"
	_ = failureReason
	env.engine._failedTask(io.ErrUnexpectedEOF)

	// exactly one callback must be queued
	callbacks := env.queue.queued("callback_manager")
	if len(callbacks) != 1 {
		t.Fatalf("expected exactly 1 callback, got %d", len(callbacks))
	}

	cbBytes, err := json.Marshal(callbacks[0].Payload)
	if err != nil {
		t.Fatalf("cannot marshal callback: %v", err)
	}
	var callback data.Callback
	if err := json.Unmarshal(cbBytes, &callback); err != nil {
		t.Fatalf("cannot unmarshal callback: %v", err)
	}

	if !callback.Error {
		t.Errorf("expected callback to be marked as error")
	}
	if !strings.Contains(callback.Message, io.ErrUnexpectedEOF.Error()) {
		t.Errorf("expected callback message to contain failure reason, got %q", callback.Message)
	}
	if callback.ProcessingLogFile.FullPath() == "" {
		t.Errorf("expected failure callback to include a processing log location")
	}

	// task must be marked failed
	if got := len(env.queue.failed("video_transcoder")); got != 1 {
		t.Fatalf("expected task to be marked failed once, got %d", got)
	}

	// temporary files must be removed after retries are exhausted
	if _, err := os.Stat(temporaryLog.FullPath()); !os.IsNotExist(err) {
		t.Errorf("temporary log file still exists after retries exhausted")
	}
	if _, err := os.Stat(temporaryInput.FullPath()); !os.IsNotExist(err) {
		t.Errorf("temporary input file still exists after retries exhausted")
	}
}

// TestFailedTaskCreatesCallbackAtMostOnce verifies duplicate finalization does
// not produce duplicate callbacks for the same task.
func TestFailedTaskCreatesCallbackAtMostOnce(t *testing.T) {
	env := newTestEnv(t, data.LocalFileSystemType, nil)

	task := sampleTask(t, t.TempDir(), data.LocalFileSystemType)
	env.engine._queueable = &data.Queueable{ID: task.ID, Payload: task}
	env.engine._taskPayload = &task
	env.engine._temporaryWorkingPath = env.workPath
	env.queue.retries["video_transcoder"] = map[string]int{task.ID: 5} // above limit

	env.engine._failedTask(io.EOF)
	env.engine._failedTask(io.EOF) // duplicate finalization

	callbacks := env.queue.queued("callback_manager")
	if len(callbacks) != 1 {
		t.Fatalf("expected exactly 1 callback despite duplicate finalization, got %d", len(callbacks))
	}
	if got := len(env.queue.failed("video_transcoder")); got != 1 {
		t.Fatalf("expected exactly 1 failed transition, got %d", got)
	}
}

// TestFailureCallbackIncludesLogLocationBeforeLogCreated verifies that a task
// failing before its temporary log file exists still reports a processing log
// location to the user.
func TestFailureCallbackIncludesLogLocationBeforeLogCreated(t *testing.T) {
	env := newTestEnv(t, data.LocalFileSystemType, nil)

	task := sampleTask(t, t.TempDir(), data.LocalFileSystemType)
	env.engine._queueable = &data.Queueable{ID: task.ID, Payload: task}
	env.engine._taskPayload = &task
	env.engine._temporaryProcessingLogFile = nil // preparation failed before log creation

	env.queue.retries["video_transcoder"] = map[string]int{task.ID: 5} // above limit

	env.engine._failedTask(io.EOF)

	callbacks := env.queue.queued("callback_manager")
	if len(callbacks) != 1 {
		t.Fatalf("expected exactly 1 callback, got %d", len(callbacks))
	}

	cbBytes, err := json.Marshal(callbacks[0].Payload)
	if err != nil {
		t.Fatalf("cannot marshal callback: %v", err)
	}
	var callback data.Callback
	if err := json.Unmarshal(cbBytes, &callback); err != nil {
		t.Fatalf("cannot unmarshal callback: %v", err)
	}

	if callback.ProcessingLogFile.FileName == "" || callback.ProcessingLogFile.FilePath == "" {
		t.Fatalf("expected failure callback to report a processing log location, got %+v", callback.ProcessingLogFile)
	}
}

// TestFailedTaskObjectStorageCleansAndReportsLogConsistently verifies that in
// object storage mode the failure cleanup and callback log location behave the
// same way as in local storage mode.
func TestFailedTaskObjectStorageCleansAndReportsLogConsistently(t *testing.T) {
	base := t.TempDir()
	workPath := filepath.Join(base, "workspace")
	// a bucket-like path inside the temp dir keeps the fake file manager from
	// writing next to the package sources while still modelling a bucket name.
	logBucket := filepath.Join(base, "buckets", "rasbora-transcoder-processing-logs")

	cfg := config.New(&fakeConfigManager{values: map[string]interface{}{
		"Filesystem.Type": data.ObjectFileSystemType.String(),
		"Filesystem.LocalStorage.Folders.TemporaryWorkingPath":      workPath,
		"Filesystem.ObjectStorage.Buckets.TranscoderProcessingLogs": logBucket,
		"Filesystem.ObjectStorage.Buckets.TranscoderOutputVideos":   "out-bucket",
		"Components.VideoTranscoding.MakeAsFailedAfterRetry":        2,
		"Components.VideoTranscoding.Engine.Ffmpeg.Handlers":        []string{"rasbora:/default.handler"},
	}})

	queue := newFakeQueue()
	engine := &FfmpegTranscoderEngine{
		Config:                   cfg,
		Logger:                   newTestLogger(t),
		Database:                 database.New(queue),
		FileSystem:               filesystem.NewFileSystem(&fakeFileManager{}),
		_videoTranscoderQueue:    "video_transcoder",
		_callbackManagerQueue:    "callback_manager",
		_videoTranscoderWorkerID: "test-worker",
	}

	task := sampleTask(t, base, data.ObjectFileSystemType)
	engine._queueable = &data.Queueable{ID: task.ID, Payload: task}
	engine._taskPayload = &task

	if err := os.MkdirAll(workPath, 0o755); err != nil {
		t.Fatalf("cannot create work path: %v", err)
	}
	temporaryLog := data.File{FileName: "task-1.log", FilePath: workPath}
	if err := os.WriteFile(temporaryLog.FullPath(), []byte("ffmpeg failed"), 0o644); err != nil {
		t.Fatalf("cannot create temporary log: %v", err)
	}
	engine._temporaryProcessingLogFile = &temporaryLog
	engine._temporaryWorkingPath = workPath

	queue.retries["video_transcoder"] = map[string]int{task.ID: 2} // at the limit

	engine._failedTask(io.EOF)

	// the failure callback reports the processing log bucket, exactly like the
	// local mode reports the log folder.
	callbacks := queue.queued("callback_manager")
	if len(callbacks) != 1 {
		t.Fatalf("expected exactly 1 callback, got %d", len(callbacks))
	}
	cbBytes, _ := json.Marshal(callbacks[0].Payload)
	var callback data.Callback
	if err := json.Unmarshal(cbBytes, &callback); err != nil {
		t.Fatalf("cannot unmarshal callback: %v", err)
	}
	if callback.ProcessingLogFile.FilePath != logBucket {
		t.Fatalf("expected processing log bucket %q, got %q", logBucket, callback.ProcessingLogFile.FilePath)
	}

	// per-task temporary files are removed regardless of storage mode
	if _, err := os.Stat(temporaryLog.FullPath()); !os.IsNotExist(err) {
		t.Errorf("temporary log file still exists after failure in object storage mode")
	}
	if len(queue.failed("video_transcoder")) != 1 {
		t.Fatalf("expected exactly 1 failed transition, got %d", len(queue.failed("video_transcoder")))
	}
}

// TestUnknownFileSystemTypeFailsWithoutPanic verifies an unsupported filesystem
// type produces a failure instead of a nil-pointer panic.
func TestUnknownFileSystemTypeFailsWithoutPanic(t *testing.T) {
	env := newTestEnv(t, data.LocalFileSystemType, nil)

	task := sampleTask(t, t.TempDir(), data.FileSystemType("Unsupported"))
	env.engine._taskPayload = &task
	env.engine._queueable = &data.Queueable{ID: task.ID}
	env.engine._temporaryWorkingPath = env.workPath
	if err := os.MkdirAll(env.workPath, 0o755); err != nil {
		t.Fatalf("cannot create work path: %v", err)
	}

	if err := env.engine._prepareInputVideoFile(); err == nil {
		t.Fatalf("expected an error for unsupported filesystem type")
	}
}

// TestPrepareTemporaryOutputVideoFilesRejectsInvalidQuality verifies malformed
// output args produce a returned error instead of panicking.
func TestPrepareTemporaryOutputVideoFilesRejectsInvalidQuality(t *testing.T) {
	env := newTestEnv(t, data.LocalFileSystemType, nil)

	task := sampleTask(t, t.TempDir(), data.LocalFileSystemType)
	task.VideoTranscoder.Output.Args = []map[string]interface{}{
		{"quality": 123},
	}
	env.engine._taskPayload = &task
	env.engine._queueable = &data.Queueable{ID: task.ID}
	env.engine._temporaryWorkingPath = env.workPath

	if err := env.engine._prepareTemporaryOutputVideoFiles(); err == nil {
		t.Fatalf("expected an error for non-string quality")
	}
}
