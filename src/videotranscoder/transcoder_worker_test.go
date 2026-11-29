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
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"openseawave.com/rasbora/internal/config"
	"openseawave.com/rasbora/internal/data"
	"openseawave.com/rasbora/internal/database"
	"openseawave.com/rasbora/internal/filesystem"
)

// sequenceQueue returns a different scripted result per Dequeue call, so a
// worker loop can be driven through several tasks deterministically.
type sequenceQueue struct {
	mu       sync.Mutex
	sequence []dequeueResult
	calls    int
	enqueued []data.Queueable
	failed   []data.Queueable
}

type dequeueResult struct {
	item data.Queueable
	err  error
}

func (s *sequenceQueue) SendHeartbeat(string, string) error { return nil }
func (s *sequenceQueue) Enqueue(queueName string, item data.Queueable) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enqueued = append(s.enqueued, item)
	return nil
}
func (s *sequenceQueue) Processing(string, map[string]interface{}) error { return nil }
func (s *sequenceQueue) SendSystemRadarScannerData(map[string]interface{}) error {
	return nil
}
func (s *sequenceQueue) SendLogsToDatabase(map[string]interface{}) error { return nil }

func (s *sequenceQueue) Dequeue(queueName, workerId string) (data.Queueable, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.calls >= len(s.sequence) {
		return data.Queueable{}, io.EOF
	}
	result := s.sequence[s.calls]
	s.calls++
	return result.item, result.err
}

func (s *sequenceQueue) Failed(queueName string, item data.Queueable, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = append(s.failed, item)
	return nil
}

func (s *sequenceQueue) Finished(queueName string, item data.Queueable) error { return nil }

func (s *sequenceQueue) TotalRetry(queueName string, item data.Queueable) int {
	// above the configured limit so failures are terminal immediately
	return 100
}

func (s *sequenceQueue) processedCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *sequenceQueue) failedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.failed)
}

// TestWorkerSurvivesPreparationFailureAndProcessesNextTask verifies that a
// panic-level failure while preparing one task does not terminate the worker
// loop, and a following task is still dequeued and handled.
func TestWorkerSurvivesPreparationFailureAndProcessesNextTask(t *testing.T) {
	base := t.TempDir()
	workPath := filepath.Join(base, "workspace")

	cfg := config.New(&fakeConfigManager{values: map[string]interface{}{
		"Filesystem.Type": data.LocalFileSystemType.String(),
		"Filesystem.LocalStorage.Folders.TemporaryWorkingPath":     workPath,
		"Filesystem.LocalStorage.Folders.TranscoderProcessingLogs": filepath.Join(base, "logs"),
		"Filesystem.LocalStorage.Folders.TranscoderOutputVideos":   filepath.Join(base, "out"),
		"Components.VideoTranscoding.MakeAsFailedAfterRetry":       1,
		"Components.VideoTranscoding.CheckNewTaskInterval":         0,
		"Components.VideoTranscoding.Queue":                        "video_transcoder",
		"Components.CallbackManager.Queue":                         "callback_manager",
		"Components.VideoTranscoding.Engine.Ffmpeg.Handlers":       []string{"rasbora:/default.handler"},
	}})

	// task 1 has a payload that cannot be decoded into a task (a malformed
	// preparation input); task 2 is a well-formed task whose input is missing,
	// which also fails during preparation.
	brokenTask1 := data.Queueable{ID: "broken-1", Payload: make(chan int)}
	missingInput := sampleTask(t, base, data.LocalFileSystemType)
	missingInput.VideoTranscoder.InputVideo.FilePath = filepath.Join(base, "nope")
	missingInput.ID = "task-2"
	brokenTask2 := data.Queueable{ID: "task-2", Payload: missingInput}

	queue := &sequenceQueue{
		sequence: []dequeueResult{
			{item: brokenTask1},
			{item: brokenTask2},
			{err: io.EOF},
		},
	}

	engine := &FfmpegTranscoderEngine{
		Config:                   cfg,
		Logger:                   newTestLogger(t),
		Database:                 database.New(queue),
		FileSystem:               filesystem.NewFileSystem(&fakeFileManager{}),
		_videoTranscoderQueue:    "video_transcoder",
		_callbackManagerQueue:    "callback_manager",
		_videoTranscoderWorkerID: "test-worker",
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		engine.StarTranscoderEngine(ctx)
		close(done)
	}()

	// wait until the worker has consumed all scripted tasks; if the worker died
	// on the first failure this condition never holds.
	deadline := time.After(5 * time.Second)
	for queue.processedCalls() < len(queue.sequence) {
		select {
		case <-deadline:
			cancel()
			t.Fatalf("worker stopped after %d dequeues; expected it to keep processing", queue.processedCalls())
		case <-time.After(20 * time.Millisecond):
		}
	}

	cancel()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("worker did not shut down after context cancellation")
	}

	// both tasks must have reached a terminal failed state
	if got := queue.failedCount(); got < 2 {
		t.Fatalf("expected both failing tasks to be finalized, got %d", got)
	}

	// no temporary file may remain in the working directory
	if entries, err := os.ReadDir(workPath); err == nil {
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), ".") {
				t.Errorf("temporary artifact left behind: %v", entry.Name())
			}
		}
	}
}
