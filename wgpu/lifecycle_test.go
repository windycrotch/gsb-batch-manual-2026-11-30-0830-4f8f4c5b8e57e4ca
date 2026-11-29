package wgpu

import (
	"errors"
	"sync"
	"testing"

	"github.com/gogpu/gputypes"
)

// newLifecycleDevice is the shared setup helper for lifecycle tests: it
// returns a live device (and its queue) or skips the test when no GPU/native
// library is available in the environment.
func newLifecycleDevice(t *testing.T) (*Device, *Queue) {
	t.Helper()
	if err := Init(); err != nil {
		t.Skipf("wgpu-native not available: %v", err)
	}
	inst, err := CreateInstance(nil)
	if err != nil {
		t.Skipf("CreateInstance unavailable: %v", err)
	}
	t.Cleanup(inst.Release)
	adapter, err := inst.RequestAdapter(nil)
	if err != nil {
		t.Skipf("RequestAdapter unavailable: %v", err)
	}
	t.Cleanup(adapter.Release)
	device, err := adapter.RequestDevice(nil)
	if err != nil {
		t.Skipf("RequestDevice unavailable: %v", err)
	}
	t.Cleanup(device.Release)
	queue := device.Queue()
	if queue == nil {
		t.Fatal("device queue is nil")
	}
	t.Cleanup(queue.Release)
	return device, queue
}

func newLifecycleEncoder(t *testing.T, device *Device) *CommandEncoder {
	t.Helper()
	enc, err := device.CreateCommandEncoder(nil)
	if err != nil {
		t.Fatalf("CreateCommandEncoder failed: %v", err)
	}
	t.Cleanup(enc.Release)
	return enc
}

func newLifecycleBuffer(t *testing.T, device *Device, size uint64, usage gputypes.BufferUsage) *Buffer {
	t.Helper()
	buf, err := device.CreateBuffer(&BufferDescriptor{
		Usage: usage,
		Size:  size,
	})
	if err != nil {
		t.Fatalf("CreateBuffer failed: %v", err)
	}
	t.Cleanup(buf.Release)
	return buf
}

func newLifecycleColorView(t *testing.T, device *Device) *TextureView {
	t.Helper()
	tex, err := device.CreateTexture(&TextureDescriptor{
		Usage: gputypes.TextureUsageRenderAttachment | gputypes.TextureUsageCopyDst,
		Size: gputypes.Extent3D{
			Width:              16,
			Height:             16,
			DepthOrArrayLayers: 1,
		},
		Format:        gputypes.TextureFormatBGRA8Unorm,
		MipLevelCount: 1,
		SampleCount:   1,
	})
	if err != nil {
		t.Fatalf("CreateTexture failed: %v", err)
	}
	t.Cleanup(tex.Release)
	view, err := tex.CreateView(nil)
	if err != nil {
		t.Fatalf("CreateView failed: %v", err)
	}
	t.Cleanup(view.Release)
	return view
}

func newLifecycleRenderPass(t *testing.T, enc *CommandEncoder, view *TextureView) *RenderPassEncoder {
	t.Helper()
	pass, err := enc.BeginRenderPass(&RenderPassDescriptor{
		ColorAttachments: []RenderPassColorAttachment{{
			View:       view,
			LoadOp:     gputypes.LoadOpClear,
			StoreOp:    gputypes.StoreOpStore,
			ClearValue: Color{R: 0, G: 0, B: 0, A: 1},
		}},
	})
	if err != nil {
		t.Fatalf("BeginRenderPass failed: %v", err)
	}
	t.Cleanup(pass.Release)
	return pass
}

// requireLifecycleError asserts that err is a recognizable *WGPUError and
// (optionally) that its Op matches wantOp.
func requireLifecycleError(t *testing.T, err error, wantOp string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error (op=%q), got nil", wantOp)
	}
	var werr *WGPUError
	if !errors.As(err, &werr) {
		t.Fatalf("expected *WGPUError, got %T: %v", err, err)
	}
	if wantOp != "" && werr.Op != wantOp {
		t.Fatalf("expected error op %q, got %q (%v)", wantOp, werr.Op, err)
	}
}

// =============================================================================
// Happy path: normal frame flow still works end to end.
// =============================================================================

func TestLifecycle_HappyPath_ComputePassAndSubmit(t *testing.T) {
	device, queue := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)

	// An empty compute pass is valid and exercises begin/end/finish/submit
	// without needing a pipeline (pipeline creation is broken in this
	// wgpu-native v29 build — see the bindgroup-layout baseline crashes).
	pass, err := enc.BeginComputePass(nil)
	if err != nil {
		t.Fatalf("BeginComputePass failed: %v", err)
	}
	if err := pass.End(); err != nil {
		t.Fatalf("End failed: %v", err)
	}
	pass.Release()

	cb, err := enc.Finish(nil)
	if err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
	defer cb.Release()

	idx, err := queue.Submit(cb)
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if idx == 0 {
		t.Fatal("expected non-zero submission index")
	}
	device.Poll(true)
}

func TestLifecycle_HappyPath_RenderPass(t *testing.T) {
	device, queue := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	view := newLifecycleColorView(t, device)

	pass := newLifecycleRenderPass(t, enc, view)
	// An empty render pass is valid; draw calls require a render pipeline,
	// which cannot be created in this wgpu-native v29 build.
	if err := pass.End(); err != nil {
		t.Fatalf("End failed: %v", err)
	}
	pass.Release()

	cb, err := enc.Finish(nil)
	if err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
	if _, err := queue.Submit(cb); err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	cb.Release()
	device.Poll(true)
}

func TestLifecycle_HappyPath_CopyBeforeFinish(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	src := newLifecycleBuffer(t, device, 64, gputypes.BufferUsageCopySrc|gputypes.BufferUsageCopyDst)
	dst := newLifecycleBuffer(t, device, 64, gputypes.BufferUsageCopyDst)

	if err := enc.CopyBufferToBuffer(src, 0, dst, 0, 64); err != nil {
		t.Fatalf("CopyBufferToBuffer failed: %v", err)
	}
	if err := enc.ClearBuffer(dst, 0, 64); err != nil {
		t.Fatalf("ClearBuffer failed: %v", err)
	}
	if _, err := enc.Finish(nil); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
}

func TestLifecycle_HappyPath_EmptySubmit(t *testing.T) {
	_, queue := newLifecycleDevice(t)
	idx, err := queue.Submit()
	if err != nil {
		t.Fatalf("empty Submit should succeed, got %v", err)
	}
	if idx != 0 {
		t.Fatalf("empty Submit index = %d, want 0", idx)
	}
}

// =============================================================================
// Pass lifecycle: repeat end, recording after end, release semantics.
// =============================================================================

func TestLifecycle_ComputePass_DoubleEndAndRecordAfterEnd(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	pass, err := enc.BeginComputePass(nil)
	if err != nil {
		t.Fatalf("BeginComputePass failed: %v", err)
	}
	if err := pass.End(); err != nil {
		t.Fatalf("first End failed: %v", err)
	}

	// Repeat end must be a recognizable error, not silent success.
	requireLifecycleError(t, pass.End(), "ComputePassEncoder.End")
	requireLifecycleError(t, pass.SetPipeline(nil), "ComputePassEncoder.SetPipeline")
	requireLifecycleError(t, pass.DispatchWorkgroups(1, 1, 1), "ComputePassEncoder.DispatchWorkgroups")
	requireLifecycleError(t, pass.DispatchWorkgroupsIndirect(nil, 0), "ComputePassEncoder.DispatchWorkgroupsIndirect")
	requireLifecycleError(t, pass.SetBindGroup(0, nil, nil), "ComputePassEncoder.SetBindGroup")

	// After ending the pass, the encoder must accept encoder-level work again.
	cb, err := enc.Finish(nil)
	if err != nil {
		t.Fatalf("Finish after ended pass failed: %v", err)
	}
	cb.Release()
	pass.Release()
}

func TestLifecycle_RenderPass_DoubleEndAndRecordAfterEnd(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	view := newLifecycleColorView(t, device)
	pass := newLifecycleRenderPass(t, enc, view)

	if err := pass.End(); err != nil {
		t.Fatalf("first End failed: %v", err)
	}
	requireLifecycleError(t, pass.End(), "RenderPassEncoder.End")
	requireLifecycleError(t, pass.Draw(1, 1, 0, 0), "RenderPassEncoder.Draw")
	requireLifecycleError(t, pass.DrawIndexed(1, 1, 0, 0, 0), "RenderPassEncoder.DrawIndexed")
	requireLifecycleError(t, pass.SetViewport(0, 0, 1, 1, 0, 1), "RenderPassEncoder.SetViewport")
	requireLifecycleError(t, pass.SetScissorRect(0, 0, 1, 1), "RenderPassEncoder.SetScissorRect")
	requireLifecycleError(t, pass.SetStencilReference(0), "RenderPassEncoder.SetStencilReference")
	requireLifecycleError(t, pass.SetBlendConstant(&Color{}), "RenderPassEncoder.SetBlendConstant")
	requireLifecycleError(t, pass.ExecuteBundles(nil), "RenderPassEncoder.ExecuteBundles")
	requireLifecycleError(t, pass.PushDebugGroup("g"), "RenderPassEncoder.PushDebugGroup")
	requireLifecycleError(t, pass.PopDebugGroup(), "RenderPassEncoder.PopDebugGroup")
	requireLifecycleError(t, pass.InsertDebugMarker("m"), "RenderPassEncoder.InsertDebugMarker")

	cb, err := enc.Finish(nil)
	if err != nil {
		t.Fatalf("Finish after ended render pass failed: %v", err)
	}
	cb.Release()
	pass.Release()
}

func TestLifecycle_Pass_UseAfterRelease(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)

	cpe, err := enc.BeginComputePass(nil)
	if err != nil {
		t.Fatalf("BeginComputePass failed: %v", err)
	}
	cpe.Release()
	requireLifecycleError(t, cpe.End(), "ComputePassEncoder.End")
	requireLifecycleError(t, cpe.DispatchWorkgroups(1, 1, 1), "ComputePassEncoder.DispatchWorkgroups")
	// Releasing again must be a safe no-op (no panic, no double native release).
	cpe.Release()
	cpe.Release()

	// A properly ended compute pass detaches from its encoder so it can finish.
	enc2 := newLifecycleEncoder(t, device)
	cpe2, err := enc2.BeginComputePass(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cpe2.End(); err != nil {
		t.Fatal(err)
	}
	cpe2.Release()
	cb, err := enc2.Finish(nil)
	if err != nil {
		t.Fatalf("Finish after ended+released pass failed: %v", err)
	}
	cb.Release()

	// Render pass variant: release after end keeps the frame flow valid.
	enc3 := newLifecycleEncoder(t, device)
	view := newLifecycleColorView(t, device)
	rpe := newLifecycleRenderPass(t, enc3, view)
	if err := rpe.End(); err != nil {
		t.Fatal(err)
	}
	rpe.Release()
	requireLifecycleError(t, rpe.End(), "RenderPassEncoder.End")
	requireLifecycleError(t, rpe.Draw(1, 1, 0, 0), "RenderPassEncoder.Draw")
	rpe.Release()
	cb2, err := enc3.Finish(nil)
	if err != nil {
		t.Fatalf("Finish after ended+released render pass failed: %v", err)
	}
	cb2.Release()
}

func TestLifecycle_Pass_ReleaseWithoutEndIsMemorySafe(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc, err := device.CreateCommandEncoder(nil)
	if err != nil {
		t.Fatal(err)
	}
	pass, err := enc.BeginComputePass(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Release without End must not panic or double-free. The encoder itself
	// is released afterwards, which is the documented cleanup path for an
	// abandoned frame.
	pass.Release()
	pass.Release()
	enc.Release()
	enc.Release()
}

// =============================================================================
// Encoder lifecycle: finished/invalid/released states.
// =============================================================================

func TestLifecycle_Encoder_RecordAfterFinish(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	buf := newLifecycleBuffer(t, device, 64, gputypes.BufferUsageCopyDst)

	cb, err := enc.Finish(nil)
	if err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
	cb.Release()

	// A finished encoder rejects every recording entry point.
	requireLifecycleError(t, enc.ClearBuffer(buf, 0, 64), "ClearBuffer")
	requireLifecycleError(t, enc.CopyBufferToBuffer(buf, 0, buf, 0, 64), "CopyBufferToBuffer")
	requireLifecycleError(t, enc.CopyBufferToTexture(nil, nil, nil), "CopyBufferToTexture")
	requireLifecycleError(t, enc.CopyTextureToBuffer(nil, nil, nil), "CopyTextureToBuffer")
	requireLifecycleError(t, enc.CopyTextureToBufferRaw(nil, nil, nil), "CopyTextureToBufferRaw")
	requireLifecycleError(t, enc.CopyTextureToTexture(nil, nil, nil), "CopyTextureToTexture")
	requireLifecycleError(t, enc.CopyTextureToTextureRaw(nil, nil, nil), "CopyTextureToTextureRaw")
	requireLifecycleError(t, enc.InsertDebugMarker("m"), "InsertDebugMarker")
	requireLifecycleError(t, enc.PushDebugGroup("g"), "PushDebugGroup")
	requireLifecycleError(t, enc.PopDebugGroup(), "PopDebugGroup")
	requireLifecycleError(t, enc.WriteTimestamp(nil, 0), "WriteTimestamp")
	requireLifecycleError(t, enc.ResolveQuerySet(nil, 0, 0, nil, 0), "ResolveQuerySet")

	// No new passes after a successful Finish.
	_, err = enc.BeginComputePass(nil)
	requireLifecycleError(t, err, "BeginComputePass")
	_, err = enc.BeginRenderPass(&RenderPassDescriptor{
		ColorAttachments: []RenderPassColorAttachment{{View: newLifecycleColorView(t, device)}},
	})
	requireLifecycleError(t, err, "BeginRenderPass")
}

func TestLifecycle_Encoder_DoubleFinish(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)

	cb, err := enc.Finish(nil)
	if err != nil {
		t.Fatalf("first Finish failed: %v", err)
	}
	cb.Release()

	_, err = enc.Finish(nil)
	requireLifecycleError(t, err, "CommandEncoder.Finish")
}

func TestLifecycle_Encoder_FinishWithOpenPassFailsCleanly(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	pass, err := enc.BeginComputePass(nil)
	if err != nil {
		t.Fatal(err)
	}

	// Finishing with an open pass must fail in Go before native aborts, and
	// must not hand back a command buffer.
	cb, ferr := enc.Finish(nil)
	if ferr == nil {
		t.Fatal("expected Finish with open pass to fail")
	}
	if cb != nil {
		cb.Release()
		t.Fatal("expected no command buffer on failed Finish")
	}

	// The pass is still usable; end it normally, then Finish must succeed.
	if err := pass.End(); err != nil {
		t.Fatalf("End after rejected Finish failed: %v", err)
	}
	pass.Release()
	cb2, err := enc.Finish(nil)
	if err != nil {
		t.Fatalf("Finish after closing the pass failed: %v", err)
	}
	cb2.Release()
}

func TestLifecycle_Encoder_OnlyOnePassAtATime(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	first, err := enc.BeginComputePass(nil)
	if err != nil {
		t.Fatal(err)
	}
	// A second pass while the first is open is rejected.
	_, err = enc.BeginComputePass(nil)
	requireLifecycleError(t, err, "BeginComputePass")

	view := newLifecycleColorView(t, device)
	_, err = enc.BeginRenderPass(&RenderPassDescriptor{
		ColorAttachments: []RenderPassColorAttachment{{View: view}},
	})
	requireLifecycleError(t, err, "BeginRenderPass")

	// Encoder-level copies are also blocked while a pass is open.
	buf := newLifecycleBuffer(t, device, 64, gputypes.BufferUsageCopyDst)
	requireLifecycleError(t, enc.ClearBuffer(buf, 0, 64), "ClearBuffer")

	if err := first.End(); err != nil {
		t.Fatal(err)
	}
	first.Release()

	// After closing the pass, a new pass of the other kind begins fine.
	rpe := newLifecycleRenderPass(t, enc, view)
	if err := rpe.End(); err != nil {
		t.Fatal(err)
	}
	rpe.Release()
}

func TestLifecycle_Encoder_UseAfterRelease(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc, err := device.CreateCommandEncoder(nil)
	if err != nil {
		t.Fatal(err)
	}
	enc.Release()
	enc.Release() // repeated release must not panic or double-free

	// Every entry point on a released encoder is a recognizable error.
	_, err = enc.Finish(nil)
	requireLifecycleError(t, err, "CommandEncoder.Finish")
	_, err = enc.BeginComputePass(nil)
	requireLifecycleError(t, err, "BeginComputePass")
	_, err = enc.BeginRenderPass(nil)
	requireLifecycleError(t, err, "BeginRenderPass")
	requireLifecycleError(t, enc.ClearBuffer(nil, 0, 0), "ClearBuffer")
	if h := enc.Handle(); h != 0 {
		t.Fatalf("released encoder handle = %#x, want 0", h)
	}
}

func TestLifecycle_Encoder_ReleaseWhilePassOpen(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc, err := device.CreateCommandEncoder(nil)
	if err != nil {
		t.Fatal(err)
	}
	pass, err := enc.BeginComputePass(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Release the encoder first (pass still open), then the pass: no panic.
	enc.Release()
	pass.Release()
	pass.Release()
	// The pass must report itself as released.
	requireLifecycleError(t, pass.End(), "ComputePassEncoder.End")
}

func TestLifecycle_Encoder_NilReceiver(t *testing.T) {
	var enc *CommandEncoder
	_, err := enc.Finish(nil)
	requireLifecycleError(t, err, "CommandEncoder.Finish")
	_, err = enc.BeginComputePass(nil)
	requireLifecycleError(t, err, "BeginComputePass")
	requireLifecycleError(t, enc.ClearBuffer(nil, 0, 0), "ClearBuffer")
	if h := enc.Handle(); h != 0 {
		t.Fatalf("nil encoder handle = %#x, want 0", h)
	}

	var cpe *ComputePassEncoder
	requireLifecycleError(t, cpe.End(), "ComputePassEncoder.End")
	cpe.Release() // must not panic

	var rpe *RenderPassEncoder
	requireLifecycleError(t, rpe.End(), "RenderPassEncoder.End")
	rpe.Release()

	var cb *CommandBuffer
	cb.Release() // must not panic
	if h := cb.Handle(); h != 0 {
		t.Fatalf("nil command buffer handle = %#x, want 0", h)
	}
}

// TestLifecycle_Encoder_InvalidAfterNativeFinishFailure drives the encoder
// into its invalid state using an injected failure: a real native Finish can
// only fail when wgpu validation rejects the recorded commands, which also
// aborts in this wgpu-native build. We therefore validate the state-machine
// branch deterministically by forcing the finished state and confirming the
// retry contract remains consistent.
func TestLifecycle_Encoder_InvalidStateRetryContract(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)

	// Simulate a failed Finish transition exactly as the production code does.
	enc.mu.Lock()
	enc.state = encInvalid
	enc.mu.Unlock()

	// Invalid encoders reject everything consistently; retries never succeed.
	_, err := enc.Finish(nil)
	requireLifecycleError(t, err, "CommandEncoder.Finish")
	_, err = enc.BeginComputePass(nil)
	requireLifecycleError(t, err, "BeginComputePass")
	requireLifecycleError(t, enc.PopDebugGroup(), "PopDebugGroup")

	// A fresh encoder is the documented recovery path and still works.
	enc2 := newLifecycleEncoder(t, device)
	cb, err := enc2.Finish(nil)
	if err != nil {
		t.Fatalf("fresh encoder Finish failed: %v", err)
	}
	cb.Release()
}

// =============================================================================
// Submit path: invalid buffers must never be partially submitted.
// =============================================================================

func TestLifecycle_Submit_RejectsInvalidBuffers(t *testing.T) {
	device, queue := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	good, err := enc.Finish(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer good.Release()

	t.Run("nil_buffer", func(t *testing.T) {
		_, err := queue.Submit(nil)
		requireLifecycleError(t, err, "Queue.Submit")
	})
	t.Run("zero_handle_buffer", func(t *testing.T) {
		_, err := queue.Submit(&CommandBuffer{})
		requireLifecycleError(t, err, "Queue.Submit")
	})
	t.Run("released_buffer", func(t *testing.T) {
		enc2 := newLifecycleEncoder(t, device)
		released, err := enc2.Finish(nil)
		if err != nil {
			t.Fatal(err)
		}
		released.Release()
		_, err = queue.Submit(released)
		requireLifecycleError(t, err, "Queue.Submit")
	})
	t.Run("mixed_batch_first_invalid", func(t *testing.T) {
		// Invalid entry anywhere in the batch rejects the whole batch before
		// any native submission happens.
		_, err := queue.Submit(&CommandBuffer{}, good)
		requireLifecycleError(t, err, "Queue.Submit")
	})
	t.Run("mixed_batch_second_invalid", func(t *testing.T) {
		_, err := queue.Submit(good, &CommandBuffer{})
		requireLifecycleError(t, err, "Queue.Submit")
	})
}

func TestLifecycle_Submit_RejectedBatchIsNotSubmitted(t *testing.T) {
	device, queue := newLifecycleDevice(t)

	// Two valid buffers.
	var valid []*CommandBuffer
	for range 2 {
		enc := newLifecycleEncoder(t, device)
		cb, err := enc.Finish(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cb.Release()
		valid = append(valid, cb)
	}

	// A batch containing an invalid buffer must be refused entirely.
	_, err := queue.Submit(valid[0], &CommandBuffer{}, valid[1])
	requireLifecycleError(t, err, "Queue.Submit")

	// The refused valid buffers are still submittable on their own, proving
	// the rejected batch never consumed them.
	if _, err := queue.Submit(valid...); err != nil {
		t.Fatalf("valid buffers were consumed by the rejected batch: %v", err)
	}
	device.Poll(true)
}

func TestLifecycle_Submit_NilQueue(t *testing.T) {
	var q *Queue
	_, err := q.Submit(&CommandBuffer{})
	requireLifecycleError(t, err, "Queue.Submit")
}

func TestLifecycle_CommandBuffer_DoubleRelease(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	cb, err := enc.Finish(nil)
	if err != nil {
		t.Fatal(err)
	}
	cb.Release()
	cb.Release() // must not panic or call native release twice
	cb.Release()
	if cb.Handle() != 0 {
		t.Fatal("released command buffer still reports a handle")
	}
}

// =============================================================================
// Concurrency: exactly one winner, no data races.
// =============================================================================

func TestLifecycle_Concurrent_FinishOneWinner(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	const goroutines = 8

	for range 8 {
		enc := newLifecycleEncoder(t, device)
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			success int
			failed  int
		)
		start := make(chan struct{})
		results := make([]error, goroutines)
		for i := range goroutines {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				cb, err := enc.Finish(nil)
				results[idx] = err
				if err == nil {
					mu.Lock()
					success++
					mu.Unlock()
					cb.Release()
				} else {
					mu.Lock()
					failed++
					mu.Unlock()
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if success != 1 {
			t.Fatalf("Finish success count = %d, want exactly 1", success)
		}
		if failed != goroutines-1 {
			t.Fatalf("Finish failure count = %d, want %d", failed, goroutines-1)
		}
		for i, err := range results {
			if err != nil {
				var werr *WGPUError
				if !errors.As(err, &werr) {
					t.Fatalf("goroutine %d returned non-WGPUError: %v", i, err)
				}
			}
		}
	}
}

func TestLifecycle_Concurrent_BeginPassOneWinner(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	const goroutines = 8

	t.Run("compute", func(t *testing.T) {
		enc := newLifecycleEncoder(t, device)
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			success int
			winner  *ComputePassEncoder
		)
		start := make(chan struct{})
		for range goroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				pass, err := enc.BeginComputePass(nil)
				if err == nil {
					mu.Lock()
					success++
					if winner == nil {
						winner = pass
					}
					mu.Unlock()
					// Losers cannot reach here; the single winner keeps the
					// pass open for the whole race so no second begin can
					// succeed sequentially.
				}
			}()
		}
		close(start)
		wg.Wait()
		if success != 1 {
			t.Fatalf("BeginComputePass success count = %d, want 1", success)
		}
		if err := winner.End(); err != nil {
			t.Fatalf("winner End failed: %v", err)
		}
		winner.Release()
	})

	t.Run("render", func(t *testing.T) {
		enc := newLifecycleEncoder(t, device)
		view := newLifecycleColorView(t, device)
		desc := &RenderPassDescriptor{
			ColorAttachments: []RenderPassColorAttachment{{
				View:    view,
				LoadOp:  gputypes.LoadOpClear,
				StoreOp: gputypes.StoreOpStore,
			}},
		}
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			success int
			winner  *RenderPassEncoder
		)
		start := make(chan struct{})
		for range goroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				pass, err := enc.BeginRenderPass(desc)
				if err == nil {
					mu.Lock()
					success++
					if winner == nil {
						winner = pass
					}
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		if success != 1 {
			t.Fatalf("BeginRenderPass success count = %d, want 1", success)
		}
		if err := winner.End(); err != nil {
			t.Fatalf("winner End failed: %v", err)
		}
		winner.Release()
	})
}

func TestLifecycle_Concurrent_PassEndOneWinner(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	const goroutines = 8

	t.Run("compute", func(t *testing.T) {
		enc := newLifecycleEncoder(t, device)
		pass, err := enc.BeginComputePass(nil)
		if err != nil {
			t.Fatal(err)
		}
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			success int
		)
		start := make(chan struct{})
		for range goroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := pass.End(); err == nil {
					mu.Lock()
					success++
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		if success != 1 {
			t.Fatalf("End success count = %d, want 1", success)
		}
		pass.Release()
	})

	t.Run("render", func(t *testing.T) {
		enc := newLifecycleEncoder(t, device)
		view := newLifecycleColorView(t, device)
		pass := newLifecycleRenderPass(t, enc, view)
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			success int
		)
		start := make(chan struct{})
		for range goroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := pass.End(); err == nil {
					mu.Lock()
					success++
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		if success != 1 {
			t.Fatalf("End success count = %d, want 1", success)
		}
		pass.Release()
	})
}

func TestLifecycle_Concurrent_ReleaseNoPanic(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	const goroutines = 12

	t.Run("encoder", func(t *testing.T) {
		enc, err := device.CreateCommandEncoder(nil)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range goroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				enc.Release()
			}()
		}
		close(start)
		wg.Wait()
	})

	t.Run("command_buffer", func(t *testing.T) {
		enc := newLifecycleEncoder(t, device)
		cb, err := enc.Finish(nil)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range goroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				cb.Release()
			}()
		}
		close(start)
		wg.Wait()
	})

	t.Run("pass", func(t *testing.T) {
		enc, err := device.CreateCommandEncoder(nil)
		if err != nil {
			t.Fatal(err)
		}
		pass, err := enc.BeginComputePass(nil)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range goroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				pass.Release()
			}()
		}
		close(start)
		wg.Wait()
		enc.Release()
	})
}

// TestLifecycle_Concurrent_MixedRecording hammers an encoder and its pass from
// many goroutines; run with -race to prove the state is race-free.
func TestLifecycle_Concurrent_MixedRecording(t *testing.T) {
	device, _ := newLifecycleDevice(t)
	enc := newLifecycleEncoder(t, device)
	pass, err := enc.BeginComputePass(nil)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	// Concurrent End attempts: exactly one wins; losers get an error.
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = pass.End()
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for range 50 {
			_ = enc.Handle()
		}
	}()
	close(start)
	wg.Wait()

	pass.Release()
	if _, err := enc.Finish(nil); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
}
