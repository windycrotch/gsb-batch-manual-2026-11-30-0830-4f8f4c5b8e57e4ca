// Copyright 2024 Jelly Terra
// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0
// that can be found in the LICENSE file and https://mozilla.org/MPL/2.0/.

package main

import (
	"sync"
	"time"

	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

// Reconnection policy for a failed remote endpoint.
const (
	ReconnectMaxAttempts = 5                // consecutive failures before the endpoint is declared permanently dead
	ReconnectBaseDelay   = 1 * time.Second  // delay before the first reconnect attempt
	ReconnectMaxDelay    = 15 * time.Second // upper bound of the exponential backoff
)

const (
	endpointStateActive = iota
	endpointStateReconnecting
	endpointStateDead // permanently failed, removed from writes
	endpointStateClosed
)

// RemoteEndpoint wraps a Remote with fault isolation: a failure of this
// endpoint never propagates to the session. Writes that fail move the
// endpoint into the reconnecting state; frames are dropped (not queued)
// until the reconnect succeeds, then forwarding resumes from the current
// timestamp. Reconnection is bounded - after ReconnectMaxAttempts
// consecutive failures the endpoint is marked dead and excluded from
// further writes without affecting any other endpoint.
//
// All state transitions happen under mu, so a frame is never written to
// the same endpoint twice and never written after the endpoint is closed.
type RemoteEndpoint struct {
	mu     sync.Mutex
	remote *Remote
	state  int

	dial func() (*Remote, error)
	logf func(args ...interface{})

	attempts    int
	maxAttempts int
	baseDelay   time.Duration
	maxDelay    time.Duration

	closeCh   chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup // tracks the reconnect goroutine
}

// NewRemoteEndpoint performs the initial dial (preserving the previous
// behavior: an initial connect failure aborts the route setup) and returns
// a fault-isolated endpoint.
func NewRemoteEndpoint(h *Handler, index int, host, path, key string) (*RemoteEndpoint, error) {
	dial := func() (*Remote, error) {
		return DialRemote(h, host, path, key)
	}

	remote, err := dial()
	if err != nil {
		return nil, err
	}

	e := &RemoteEndpoint{
		remote:      remote,
		state:       endpointStateActive,
		dial:        dial,
		maxAttempts: ReconnectMaxAttempts,
		baseDelay:   ReconnectBaseDelay,
		maxDelay:    ReconnectMaxDelay,
		closeCh:     make(chan struct{}),
	}
	e.logf = func(args ...interface{}) {
		h.Logln(append([]interface{}{"Endpoint", index, "(" + host + "):"}, args...)...)
	}

	return e, nil
}

// write executes op against the current connection. Any failure is
// contained: the broken connection is discarded and a bounded reconnect
// is scheduled. It always returns nil so the caller continues with the
// remaining endpoints.
func (e *RemoteEndpoint) write(op func(r *Remote) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.state != endpointStateActive {
		// Reconnecting, dead, or closed: the frame is dropped for this
		// endpoint only.
		return nil
	}

	if err := op(e.remote); err != nil {
		e.logf("write failed:", err, "- isolating endpoint and scheduling reconnect")
		e.remote.Close()
		e.remote = nil
		e.state = endpointStateReconnecting
		e.attempts = 0
		e.wg.Add(1)
		go e.reconnectLoop()
	}

	return nil
}

func (e *RemoteEndpoint) reconnectLoop() {
	defer e.wg.Done()

	delay := e.baseDelay

	for {
		e.mu.Lock()
		if e.state != endpointStateReconnecting {
			e.mu.Unlock()
			return
		}
		if e.attempts >= e.maxAttempts {
			e.state = endpointStateDead
			e.mu.Unlock()
			e.logf("reconnect limit reached - endpoint permanently removed from writes")
			return
		}
		e.attempts++
		e.mu.Unlock()

		// Interruptible backoff so session close is not delayed.
		timer := time.NewTimer(delay)
		select {
		case <-e.closeCh:
			timer.Stop()
			return
		case <-timer.C:
		}

		e.logf("reconnecting (attempt", e.attempts, "of", e.maxAttempts, ")...")
		remote, err := e.dial()

		e.mu.Lock()
		if e.state != endpointStateReconnecting {
			// Session was closed while dialing.
			e.mu.Unlock()
			if remote != nil {
				remote.Close()
			}
			return
		}
		if err != nil {
			e.logf("reconnect failed:", err)
			e.mu.Unlock()
			delay *= 2
			if delay > e.maxDelay {
				delay = e.maxDelay
			}
			continue
		}

		e.remote = remote
		e.state = endpointStateActive
		e.attempts = 0
		e.mu.Unlock()
		e.logf("reconnected - resuming from current timestamp")
		return
	}
}

// Close shuts the endpoint down exactly once, including an in-flight
// reconnect, and blocks until the reconnect goroutine has exited.
func (e *RemoteEndpoint) Close() {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.state = endpointStateClosed
		remote := e.remote
		e.remote = nil
		e.mu.Unlock()

		close(e.closeCh)

		if remote != nil {
			remote.Close()
		}

		e.wg.Wait()
	})
}

func (e *RemoteEndpoint) WriteAudio(timestamp uint32, payload []byte) error {
	return e.write(func(r *Remote) error {
		return r.WriteAudio(timestamp, payload)
	})
}

func (e *RemoteEndpoint) WriteVideo(timestamp uint32, payload []byte) error {
	return e.write(func(r *Remote) error {
		return r.WriteVideo(timestamp, payload)
	})
}

func (e *RemoteEndpoint) WriteSetFrame(timestamp uint32, data *rtmpmsg.DataMessage) error {
	return e.write(func(r *Remote) error {
		return r.WriteSetFrame(timestamp, data)
	})
}
