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

package callbacks

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"openseawave.com/rasbora/internal/config"
	"openseawave.com/rasbora/internal/data"
	"openseawave.com/rasbora/internal/database"
	"openseawave.com/rasbora/internal/logger"
)

// fakeConfigManager implements config.Interface with an in-memory map.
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

// fakeQueue is an in-memory database.Interface for callback tests.
type fakeQueue struct {
	mu         sync.Mutex
	items      []data.Queueable
	retries    map[string]int
	failed     []data.Queueable
	finished   []data.Queueable
	enqueueErr error
}

func newFakeQueue() *fakeQueue {
	return &fakeQueue{retries: map[string]int{}}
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
	f.retries[item.ID]++
	f.items = append(f.items, item)
	return nil
}

func (f *fakeQueue) Dequeue(queueName, workerId string) (data.Queueable, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.items) == 0 {
		return data.Queueable{}, io.EOF
	}
	item := f.items[0]
	f.items = f.items[1:]
	return item, nil
}

func (f *fakeQueue) Failed(queueName string, item data.Queueable, err error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed = append(f.failed, item)
	return nil
}

func (f *fakeQueue) Finished(queueName string, item data.Queueable) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finished = append(f.finished, item)
	return nil
}

func (f *fakeQueue) TotalRetry(queueName string, item data.Queueable) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retries[item.ID]
}

func (f *fakeQueue) pending() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.items)
}

func (f *fakeQueue) failedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.failed)
}

func (f *fakeQueue) finishedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.finished)
}

func newTestManager(t *testing.T, retryLimit int) (*HttpCallbackManager, *fakeQueue) {
	t.Helper()

	cfg := config.New(&fakeConfigManager{values: map[string]interface{}{
		"Components.CallbackManager.Queue":                    "callback_manager",
		"Components.CallbackManager.UniqueID":                 "test-callback-worker",
		"Components.CallbackManager.CheckNewCallbackInterval": 1,
		"Components.CallbackManager.MakeAsFailedAfterRetry":   retryLimit,
		"Components.CallbackManager.Http.SendingTimeout":      5,
	}})

	queue := newFakeQueue()
	manager := &HttpCallbackManager{
		Config:   cfg,
		Database: database.New(queue),
		Logger: logger.NewWithConfig(logger.Options{
			Output: []data.LoggerOutputConfig{
				{OutputType: data.BufferLoggerOutputType, OutputWriter: io.Discard},
			},
			Level: []int{logger.ERROR, logger.INFO, logger.SUCCESS, logger.WARN, logger.DEBUG},
		}),
		workerId:   "test-callback-worker",
		_queueName: "callback_manager",
	}

	return manager, queue
}

func newCallbackQueueable(t *testing.T, url string, id string) data.Queueable {
	t.Helper()
	callback := data.Callback{
		TaskId:  "task-1",
		Error:   true,
		Message: "transcoding failed",
		URL:     url,
	}
	return data.Queueable{ID: id, Priority: 1, Payload: callback}
}

// TestSendSuccessDeliversExactlyOnce verifies a reachable receiver receives
// the callback once and the item is finalized as finished.
func TestSendSuccessDeliversExactlyOnce(t *testing.T) {
	var received int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&received, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	manager, queue := newTestManager(t, 3)
	manager._send(newCallbackQueueable(t, server.URL, "cb-1"))

	if got := atomic.LoadInt32(&received); got != 1 {
		t.Fatalf("expected exactly 1 delivery, got %d", got)
	}
	if queue.finishedCount() != 1 {
		t.Fatalf("expected callback to be finalized as finished, got %d", queue.finishedCount())
	}
	if queue.failedCount() != 0 {
		t.Fatalf("expected no failed callback, got %d", queue.failedCount())
	}
}

// TestSendUnreachableRetriesUntilLimitThenStops verifies an unreachable
// receiver causes retries up to the configured limit and then the item is
// marked failed and never re-queued.
func TestSendUnreachableRetriesUntilLimitThenStops(t *testing.T) {
	// a closed server guarantees connection refused without external services.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := server.URL
	server.Close()

	manager, queue := newTestManager(t, 1)

	// first attempt: retry count 0 < limit 1 -> re-queued
	manager._send(newCallbackQueueable(t, url, "cb-2"))
	if queue.pending() != 1 {
		t.Fatalf("expected callback to be re-queued once, got %d pending", queue.pending())
	}
	if queue.failedCount() != 0 {
		t.Fatalf("expected no failure before the retry limit, got %d", queue.failedCount())
	}

	// second attempt: retry count is now at the limit -> marked failed, not re-queued
	item, _ := queue.Dequeue("callback_manager", "test-callback-worker")
	manager._send(item)
	if queue.pending() != 0 {
		t.Fatalf("expected callback not to be re-queued after retry limit, got %d pending", queue.pending())
	}
	if queue.failedCount() != 1 {
		t.Fatalf("expected callback to be marked failed after retry limit, got %d", queue.failedCount())
	}
}

// TestSendDoesNotPanicOnNilErrorBranch verifies malformed payloads (which used
// to dereference a nil error) do not crash the callback worker.
func TestSendDoesNotPanicOnNilErrorBranch(t *testing.T) {
	manager, _ := newTestManager(t, 3)

	// a URL that cannot be parsed into a request
	q := newCallbackQueueable(t, "://not-a-valid-url", "cb-3")

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("_send panicked: %v", r)
		}
	}()

	manager._send(q)
}

// TestSendNonOKResponseIsRetried verifies a non-200 response is treated as a
// failure and retried, and that the receiver is only counted for actual requests.
func TestSendNonOKResponseIsRetried(t *testing.T) {
	var received int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&received, 1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("receiver error"))
	}))
	defer server.Close()

	manager, queue := newTestManager(t, 3)
	manager._send(newCallbackQueueable(t, server.URL, "cb-4"))

	if atomic.LoadInt32(&received) != 1 {
		t.Fatalf("expected receiver to be hit once, got %d", received)
	}
	if queue.pending() != 1 {
		t.Fatalf("expected callback to be re-queued after non-200 response, got %d pending", queue.pending())
	}
}

// TestStartCallbackManagerSurvivesRetryExhaustion verifies the worker loop keeps
// running after a callback exhausts its retries, that the exhausted item is
// marked failed, and that it is no longer re-queued.
func TestStartCallbackManagerSurvivesRetryExhaustion(t *testing.T) {
	// an unreachable receiver makes every delivery attempt fail locally.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := server.URL
	server.Close()

	manager, queue := newTestManager(t, 1)
	// Enqueue records the attempt count; placing the item directly onto the
	// waiting list with an already-exhausted count keeps the seed deterministic.
	if err := queue.Enqueue("callback_manager", newCallbackQueueable(t, url, "cb-loop")); err != nil {
		t.Fatalf("cannot seed queue: %v", err)
	}
	queue.retries["cb-loop"] = 1

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		manager.StartCallbackManager(ctx)
		close(done)
	}()

	time.Sleep(2500 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("callback manager did not stop after context cancellation")
	}

	if queue.failedCount() != 1 {
		t.Fatalf("expected exhausted callback to be marked failed, got %d", queue.failedCount())
	}
	if queue.pending() != 0 {
		t.Fatalf("expected exhausted callback not to be re-queued, got %d", queue.pending())
	}
	if queue.finishedCount() != 0 {
		t.Fatalf("expected exhausted callback not to be finalized as finished, got %d", queue.finishedCount())
	}
}
