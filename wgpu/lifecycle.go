package wgpu

import "sync"

// This file defines the explicit lifecycle state machine for command encoders,
// render/compute passes and command buffers.
//
// The underlying wgpu-native library aborts the whole process when it is asked
// to do something illegal (double-finish an encoder, finish while a pass is
// still open, submit a null command buffer, ...). The Go-side state tracked
// here rejects those calls before they reach the FFI boundary and turns them
// into identifiable errors instead.
//
// All state is guarded by the object's own mutex so that concurrent goroutines
// can only observe a single consistent transition.

// CommandEncoder lifecycle states.
const (
	// encRecording: the encoder accepts copies, debug markers and new passes.
	encRecording uint8 = iota
	// encFinished: Finish succeeded; the encoder must not record anything else.
	encFinished
	// encInvalid: Finish failed; the encoder is permanently unusable.
	encInvalid
	// encReleased: Release was called; the native handle is gone.
	encReleased
)

// Pass lifecycle states.
const (
	// passRecording: the pass accepts pipeline/bind-group/draw/dispatch calls.
	passRecording uint8 = iota
	// passEnded: End succeeded; further recording is rejected.
	passEnded
)

// Lifecycle errors are returned as *WGPUError values with recognizable Op
// names so callers can use errors.As/Is and the existing error conventions.
func lifecycleError(op, message string) error {
	return &WGPUError{Op: op, Type: ErrorTypeValidation, Message: message}
}

// beginPassLocked is the shared preamble of BeginRenderPass/BeginComputePass.
// The caller must hold no lock; this function acquires enc.mu. On success it
// leaves enc.mu held and returns the encoder's native handle. On failure it
// returns 0 and an error and leaves no lock held.
func (enc *CommandEncoder) beginPassLocked(op string) (uintptr, error) {
	if enc == nil {
		return 0, lifecycleError(op, "encoder is nil")
	}
	enc.mu.Lock()
	switch {
	case enc.handle == 0 || enc.state == encReleased:
		enc.mu.Unlock()
		return 0, lifecycleError(op, "encoder is released")
	case enc.state == encFinished:
		enc.mu.Unlock()
		return 0, lifecycleError(op, "encoder already finished; cannot begin a new pass")
	case enc.state == encInvalid:
		enc.mu.Unlock()
		return 0, lifecycleError(op, "encoder is invalid after a failed Finish; create a new encoder")
	case enc.openPass:
		enc.mu.Unlock()
		return 0, lifecycleError(op, "a pass is already active on this encoder; end it before beginning another")
	}
	return enc.handle, nil
}

// passCreatedLocked marks the encoder as having an active pass. The caller
// must hold enc.mu (acquired through beginPassLocked) and releases it.
func (enc *CommandEncoder) passCreatedLocked() {
	enc.openPass = true
	enc.mu.Unlock()
}

// passBeginFailedLocked rolls back a pass begin whose native call failed.
func (enc *CommandEncoder) passBeginFailedLocked() {
	enc.openPass = false
	enc.mu.Unlock()
}

// checkRecordable verifies that the encoder can still accept recording
// commands (copies, clears, debug markers, timestamps). It returns the native
// handle on success with enc.mu held.
func (enc *CommandEncoder) checkRecordable(op string) (uintptr, error) {
	if enc == nil {
		return 0, lifecycleError(op, "encoder is nil")
	}
	enc.mu.Lock()
	switch {
	case enc.handle == 0 || enc.state == encReleased:
		enc.mu.Unlock()
		return 0, lifecycleError(op, "encoder is released")
	case enc.state == encFinished:
		enc.mu.Unlock()
		return 0, lifecycleError(op, "encoder already finished; recording is not allowed")
	case enc.state == encInvalid:
		enc.mu.Unlock()
		return 0, lifecycleError(op, "encoder is invalid after a failed Finish")
	case enc.openPass:
		enc.mu.Unlock()
		return 0, lifecycleError(op, "a pass is active; end the pass before recording encoder-level commands")
	}
	return enc.handle, nil
}

// passCheckRecordable verifies that the pass is still open and can record.
// On success the pass mutex is held.
func passCheckRecordable(mu *sync.Mutex, state uint8, handle uintptr, op string) error {
	mu.Lock()
	switch {
	case handle == 0:
		mu.Unlock()
		return lifecycleError(op, "pass is released")
	case state == passEnded:
		mu.Unlock()
		return lifecycleError(op, "pass has already ended")
	}
	return nil
}

// clearOpenPass clears the encoder's active-pass marker. It is safe to call
// from End and Release, concurrently and repeatedly; the caller must already
// own the pass transition (its own mutex) so only one caller clears it.
func (enc *CommandEncoder) clearOpenPass() {
	if enc == nil {
		return
	}
	enc.mu.Lock()
	enc.openPass = false
	enc.mu.Unlock()
}
