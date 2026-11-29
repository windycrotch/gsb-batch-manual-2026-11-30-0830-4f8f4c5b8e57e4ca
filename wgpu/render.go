package wgpu

import (
	"math"
	"unsafe"

	"github.com/gogpu/gputypes"
)

// DepthSliceUndefined is used for 2D textures in color attachments.
const DepthSliceUndefined uint32 = 0xFFFFFFFF

// TimestampLocationUndefined indicates no timestamp write at this location.
const TimestampLocationUndefined uint32 = 0xFFFFFFFF

// Color represents RGBA color with double precision.
type Color struct {
	R, G, B, A float64
}

// renderPassColorAttachment is the native structure for color attachments.
// Uses uint32 for LoadOp/StoreOp with wgpu-native converted values.
type renderPassColorAttachment struct {
	nextInChain   uintptr // 8 bytes
	view          uintptr // 8 bytes (WGPUTextureView)
	depthSlice    uint32  // 4 bytes - MUST be DepthSliceUndefined for 2D!
	_pad1         [4]byte // 4 bytes padding
	resolveTarget uintptr // 8 bytes (WGPUTextureView, nullable)
	loadOp        uint32  // 4 bytes - wgpu-native converted value
	storeOp       uint32  // 4 bytes - wgpu-native converted value
	clearValue    Color   // 32 bytes (4 * float64)
}

// renderPassDescriptor is the native structure for render pass descriptor.
type renderPassDescriptor struct {
	nextInChain            uintptr    // 8 bytes
	label                  StringView // 16 bytes
	colorAttachmentCount   uintptr    // 8 bytes (size_t)
	colorAttachments       uintptr    // 8 bytes (pointer to array)
	depthStencilAttachment uintptr    // 8 bytes (nullable)
	occlusionQuerySet      uintptr    // 8 bytes (nullable)
	timestampWrites        uintptr    // 8 bytes (nullable)
}

// RenderPassColorAttachment describes a color attachment for a render pass.
type RenderPassColorAttachment struct {
	View          *TextureView
	ResolveTarget *TextureView // For MSAA, nil otherwise
	LoadOp        gputypes.LoadOp
	StoreOp       gputypes.StoreOp
	ClearValue    Color
}

// RenderPassDepthStencilAttachment describes a depth/stencil attachment (user API).
type RenderPassDepthStencilAttachment struct {
	View              *TextureView
	DepthLoadOp       gputypes.LoadOp
	DepthStoreOp      gputypes.StoreOp
	DepthClearValue   float32
	DepthReadOnly     bool
	StencilLoadOp     gputypes.LoadOp
	StencilStoreOp    gputypes.StoreOp
	StencilClearValue uint32
	StencilReadOnly   bool
}

// renderPassDepthStencilAttachment is the native structure (40 bytes).
// Uses uint32 for LoadOp/StoreOp with wgpu-native converted values.
type renderPassDepthStencilAttachment struct {
	view              uintptr
	depthLoadOp       uint32 // wgpu-native converted value
	depthStoreOp      uint32 // wgpu-native converted value
	depthClearValue   float32
	depthReadOnly     Bool
	stencilLoadOp     uint32 // wgpu-native converted value
	stencilStoreOp    uint32 // wgpu-native converted value
	stencilClearValue uint32
	stencilReadOnly   Bool
}

// passTimestampWrites is the native structure for v29 WGPUPassTimestampWrites.
// v29: nextInChain added as FIRST field; unifies former RenderPassTimestampWrites and ComputePassTimestampWrites.
// Layout: nextInChain(8) + querySet(8) + beginningOfPassWriteIndex(4) + endOfPassWriteIndex(4) = 24 bytes.
type passTimestampWrites struct {
	nextInChain               uintptr // 8 bytes (NEW in v29)
	querySet                  uintptr // 8 bytes (WGPUQuerySet)
	beginningOfPassWriteIndex uint32  // 4 bytes
	endOfPassWriteIndex       uint32  // 4 bytes
}

// PassTimestampWrites describes timestamp writes for a render or compute pass.
// v29: Unified struct — replaces separate RenderPassTimestampWrites and ComputePassTimestampWrites.
type PassTimestampWrites struct {
	QuerySet                  *QuerySet
	BeginningOfPassWriteIndex uint32 // Use TimestampLocationUndefined to disable
	EndOfPassWriteIndex       uint32 // Use TimestampLocationUndefined to disable
}

// RenderPassTimestampWrites is a deprecated alias for PassTimestampWrites.
// Deprecated: Use PassTimestampWrites. Renamed in wgpu-native v29.
type RenderPassTimestampWrites = PassTimestampWrites

// RenderPassDescriptor describes a render pass.
type RenderPassDescriptor struct {
	Label                  string
	ColorAttachments       []RenderPassColorAttachment
	DepthStencilAttachment *RenderPassDepthStencilAttachment
	TimestampWrites        *RenderPassTimestampWrites
}

// BeginRenderPass begins a render pass.
// Returns an error if the FFI call fails, encoder is nil/released/finished,
// desc has no color attachments, or another pass is already active. Only one
// goroutine can successfully begin a pass on an encoder at a time.
func (enc *CommandEncoder) BeginRenderPass(desc *RenderPassDescriptor) (*RenderPassEncoder, error) {
	if err := checkInit(); err != nil {
		return nil, err
	}
	const op = "BeginRenderPass"
	if desc == nil {
		return nil, &WGPUError{Op: op, Message: "descriptor is nil"}
	}
	if len(desc.ColorAttachments) == 0 {
		return nil, &WGPUError{Op: op, Message: "no color attachments"}
	}
	handle, err := enc.beginPassLocked(op)
	if err != nil {
		return nil, err
	}

	nativeColorAttachments := buildNativeColorAttachments(desc.ColorAttachments)
	depthStencilPtr := buildNativeDepthStencil(desc.DepthStencilAttachment)
	timestampWritesPtr := buildNativeTimestampWrites(desc.TimestampWrites)

	nativeDesc := renderPassDescriptor{
		nextInChain:            0,
		label:                  stringToStringView(desc.Label),
		colorAttachmentCount:   uintptr(len(nativeColorAttachments)),
		colorAttachments:       uintptr(unsafe.Pointer(&nativeColorAttachments[0])),
		depthStencilAttachment: depthStencilPtr,
		occlusionQuerySet:      0,
		timestampWrites:        timestampWritesPtr,
	}

	passNativeHandle, _, _ := procCommandEncoderBeginRenderPass.Call(
		handle,
		uintptr(unsafe.Pointer(&nativeDesc)),
	)
	if passNativeHandle == 0 {
		enc.passBeginFailedLocked()
		return nil, &WGPUError{Op: op, Message: "wgpu returned null handle"}
	}
	pass := &RenderPassEncoder{handle: passNativeHandle, state: passRecording, enc: enc}
	enc.passCreatedLocked()
	trackResource(passNativeHandle, "RenderPassEncoder")
	return pass, nil
}

// buildNativeColorAttachments converts user color attachments into the native
// wire layout. Keeping the conversion out of BeginRenderPass bounds its size.
func buildNativeColorAttachments(attachments []RenderPassColorAttachment) []renderPassColorAttachment {
	native := make([]renderPassColorAttachment, len(attachments))
	for i, ca := range attachments {
		var viewHandle uintptr
		if ca.View != nil {
			viewHandle = ca.View.handle
		}
		var resolveHandle uintptr
		if ca.ResolveTarget != nil {
			resolveHandle = ca.ResolveTarget.handle
		}
		native[i] = renderPassColorAttachment{
			nextInChain:   0,
			view:          viewHandle,
			depthSlice:    DepthSliceUndefined, // CRITICAL for 2D textures!
			resolveTarget: resolveHandle,
			loadOp:        uint32(ca.LoadOp),
			storeOp:       uint32(ca.StoreOp),
			clearValue:    ca.ClearValue,
		}
	}
	return native
}

// buildNativeDepthStencil builds the native depth/stencil attachment when the
// user descriptor contains one; otherwise it returns 0 (the native field is
// nullable). The stack-allocated structure must outlive the FFI call, which
// holds because BeginRenderPass invokes the native proc before returning.
func buildNativeDepthStencil(att *RenderPassDepthStencilAttachment) uintptr {
	if att == nil {
		return 0
	}
	depthRO := False
	if att.DepthReadOnly {
		depthRO = True
	}
	stencilRO := False
	if att.StencilReadOnly {
		stencilRO = True
	}
	native := renderPassDepthStencilAttachment{
		view:              att.View.handle,
		depthLoadOp:       uint32(att.DepthLoadOp),
		depthStoreOp:      uint32(att.DepthStoreOp),
		depthClearValue:   att.DepthClearValue,
		depthReadOnly:     depthRO,
		stencilLoadOp:     uint32(att.StencilLoadOp),
		stencilStoreOp:    uint32(att.StencilStoreOp),
		stencilClearValue: att.StencilClearValue,
		stencilReadOnly:   stencilRO,
	}
	return uintptr(unsafe.Pointer(&native))
}

// buildNativeTimestampWrites builds the v29 pass timestamp-writes structure
// when requested; otherwise it returns 0.
func buildNativeTimestampWrites(writes *PassTimestampWrites) uintptr {
	if writes == nil {
		return 0
	}
	native := passTimestampWrites{
		nextInChain:               0,
		querySet:                  writes.QuerySet.handle,
		beginningOfPassWriteIndex: writes.BeginningOfPassWriteIndex,
		endOfPassWriteIndex:       writes.EndOfPassWriteIndex,
	}
	return uintptr(unsafe.Pointer(&native))
}

// SetPipeline sets the render pipeline for this pass.
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) SetPipeline(pipeline *RenderPipeline) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.SetPipeline"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	if pipeline == nil || pipeline.handle == 0 {
		return lifecycleError(op, "pipeline is nil or released")
	}
	procRenderPassEncoderSetPipeline.Call(rpe.handle, pipeline.handle) //nolint:errcheck
	return nil
}

// SetBindGroup sets a bind group for this pass.
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) SetBindGroup(groupIndex uint32, group *BindGroup, dynamicOffsets []uint32) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.SetBindGroup"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	if group == nil || group.handle == 0 {
		return lifecycleError(op, "bind group is nil or released")
	}

	var offsetsPtr uintptr
	offsetCount := uintptr(0)
	if len(dynamicOffsets) > 0 {
		offsetsPtr = uintptr(unsafe.Pointer(&dynamicOffsets[0]))
		offsetCount = uintptr(len(dynamicOffsets))
	}

	procRenderPassEncoderSetBindGroup.Call( //nolint:errcheck
		rpe.handle,
		uintptr(groupIndex),
		group.handle,
		offsetCount,
		offsetsPtr,
	)
	return nil
}

// SetVertexBuffer sets a vertex buffer for this pass.
// It returns an error when the pass has ended, been released, or the buffer is unusable.
func (rpe *RenderPassEncoder) SetVertexBuffer(slot uint32, buffer *Buffer, offset, size uint64) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.SetVertexBuffer"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	if buffer == nil || buffer.handle == 0 {
		return lifecycleError(op, "vertex buffer is nil or released")
	}
	procRenderPassEncoderSetVertexBuffer.Call( //nolint:errcheck
		rpe.handle,
		uintptr(slot),
		buffer.handle,
		uintptr(offset),
		uintptr(size),
	)
	return nil
}

// SetIndexBuffer sets the index buffer for this pass.
// It returns an error when the pass has ended, been released, or the buffer is unusable.
func (rpe *RenderPassEncoder) SetIndexBuffer(buffer *Buffer, format gputypes.IndexFormat, offset, size uint64) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.SetIndexBuffer"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	if buffer == nil || buffer.handle == 0 {
		return lifecycleError(op, "index buffer is nil or released")
	}
	procRenderPassEncoderSetIndexBuffer.Call( //nolint:errcheck
		rpe.handle,
		buffer.handle,
		uintptr(format),
		uintptr(offset),
		uintptr(size),
	)
	return nil
}

// Draw draws primitives.
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) Draw(vertexCount, instanceCount, firstVertex, firstInstance uint32) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.Draw"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	procRenderPassEncoderDraw.Call( //nolint:errcheck
		rpe.handle,
		uintptr(vertexCount),
		uintptr(instanceCount),
		uintptr(firstVertex),
		uintptr(firstInstance),
	)
	return nil
}

// DrawIndexed draws indexed primitives.
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) DrawIndexed(indexCount, instanceCount, firstIndex uint32, baseVertex int32, firstInstance uint32) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.DrawIndexed"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	procRenderPassEncoderDrawIndexed.Call( //nolint:errcheck
		rpe.handle,
		uintptr(indexCount),
		uintptr(instanceCount),
		uintptr(firstIndex),
		uintptr(baseVertex),
		uintptr(firstInstance),
	)
	return nil
}

// DrawIndirect draws primitives using parameters from a GPU buffer.
// indirectBuffer must contain a DrawIndirectArgs structure:
//   - vertexCount (uint32)
//   - instanceCount (uint32)
//   - firstVertex (uint32)
//   - firstInstance (uint32)
//
// It returns an error when the pass has ended, been released, or the buffer is unusable.
func (rpe *RenderPassEncoder) DrawIndirect(indirectBuffer *Buffer, indirectOffset uint64) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.DrawIndirect"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	if indirectBuffer == nil || indirectBuffer.handle == 0 {
		return lifecycleError(op, "indirect buffer is nil or released")
	}
	procRenderPassEncoderDrawIndirect.Call( //nolint:errcheck
		rpe.handle,
		indirectBuffer.handle,
		uintptr(indirectOffset),
	)
	return nil
}

// DrawIndexedIndirect draws indexed primitives using parameters from a GPU buffer.
// indirectBuffer must contain a DrawIndexedIndirectArgs structure:
//   - indexCount (uint32)
//   - instanceCount (uint32)
//   - firstIndex (uint32)
//   - baseVertex (int32)
//   - firstInstance (uint32)
//
// It returns an error when the pass has ended, been released, or the buffer is unusable.
func (rpe *RenderPassEncoder) DrawIndexedIndirect(indirectBuffer *Buffer, indirectOffset uint64) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.DrawIndexedIndirect"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	if indirectBuffer == nil || indirectBuffer.handle == 0 {
		return lifecycleError(op, "indirect buffer is nil or released")
	}
	procRenderPassEncoderDrawIndexedIndirect.Call( //nolint:errcheck
		rpe.handle,
		indirectBuffer.handle,
		uintptr(indirectOffset),
	)
	return nil
}

// SetViewport sets the viewport used during the rasterization stage.
// x, y: top-left corner of the viewport in pixels
// width, height: dimensions of the viewport in pixels
// minDepth, maxDepth: depth range for the viewport (typically 0.0 to 1.0)
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) SetViewport(x, y, width, height, minDepth, maxDepth float32) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.SetViewport"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	procRenderPassEncoderSetViewport.Call( //nolint:errcheck
		rpe.handle,
		uintptr(math.Float32bits(x)),
		uintptr(math.Float32bits(y)),
		uintptr(math.Float32bits(width)),
		uintptr(math.Float32bits(height)),
		uintptr(math.Float32bits(minDepth)),
		uintptr(math.Float32bits(maxDepth)),
	)
	return nil
}

// SetScissorRect sets the scissor rectangle used during the rasterization stage.
// Pixels outside the scissor rectangle will be discarded.
// x, y: top-left corner of the scissor rectangle in pixels
// width, height: dimensions of the scissor rectangle in pixels
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) SetScissorRect(x, y, width, height uint32) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.SetScissorRect"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	procRenderPassEncoderSetScissorRect.Call( //nolint:errcheck
		rpe.handle,
		uintptr(x),
		uintptr(y),
		uintptr(width),
		uintptr(height),
	)
	return nil
}

// SetBlendConstant sets the blend constant color used by blend operations.
// It returns an error when the pass has ended, been released, or color is nil.
func (rpe *RenderPassEncoder) SetBlendConstant(color *Color) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.SetBlendConstant"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	if color == nil {
		return lifecycleError(op, "blend constant color is nil")
	}
	procRenderPassEncoderSetBlendConstant.Call( //nolint:errcheck
		rpe.handle,
		uintptr(unsafe.Pointer(color)),
	)
	return nil
}

// SetStencilReference sets the stencil reference value used by stencil operations.
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) SetStencilReference(reference uint32) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.SetStencilReference"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	procRenderPassEncoderSetStencilReference.Call( //nolint:errcheck
		rpe.handle,
		uintptr(reference),
	)
	return nil
}

// InsertDebugMarker inserts a single debug marker label into the render pass.
// This is useful for GPU debugging tools to identify specific command points.
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) InsertDebugMarker(markerLabel string) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.InsertDebugMarker"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	labelBytes := []byte(markerLabel)
	if len(labelBytes) == 0 {
		return lifecycleError(op, "marker label is empty")
	}
	label := StringView{
		Data:   uintptr(unsafe.Pointer(&labelBytes[0])),
		Length: uintptr(len(labelBytes)),
	}
	procRenderPassEncoderInsertDebugMarker.Call( //nolint:errcheck
		rpe.handle,
		uintptr(unsafe.Pointer(&label)),
	)
	return nil
}

// PushDebugGroup begins a labeled debug group in the render pass.
// Use PopDebugGroup to end the group. Groups can be nested.
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) PushDebugGroup(groupLabel string) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.PushDebugGroup"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	labelBytes := []byte(groupLabel)
	if len(labelBytes) == 0 {
		return lifecycleError(op, "group label is empty")
	}
	label := StringView{
		Data:   uintptr(unsafe.Pointer(&labelBytes[0])),
		Length: uintptr(len(labelBytes)),
	}
	procRenderPassEncoderPushDebugGroup.Call( //nolint:errcheck
		rpe.handle,
		uintptr(unsafe.Pointer(&label)),
	)
	return nil
}

// PopDebugGroup ends the current debug group in the render pass.
// Must match a preceding PushDebugGroup call.
// It returns an error when the pass has ended or been released.
func (rpe *RenderPassEncoder) PopDebugGroup() error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.PopDebugGroup"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&rpe.mu, rpe.state, rpe.handle, op); err != nil {
		return err
	}
	defer rpe.mu.Unlock()
	procRenderPassEncoderPopDebugGroup.Call(rpe.handle) //nolint:errcheck
	return nil
}

// End ends the render pass.
//
// After a successful End the pass is no longer recordable: every recording
// method and a second End call return an identifiable error. Ending an
// already-ended or released pass also returns an error instead of being
// silently ignored. Concurrent End calls serialize so that exactly one
// succeeds.
func (rpe *RenderPassEncoder) End() error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "RenderPassEncoder.End"
	if rpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	rpe.mu.Lock()
	switch {
	case rpe.handle == 0:
		rpe.mu.Unlock()
		return lifecycleError(op, "pass is released")
	case rpe.state == passEnded:
		rpe.mu.Unlock()
		return lifecycleError(op, "pass has already ended")
	}
	procRenderPassEncoderEnd.Call(rpe.handle) //nolint:errcheck
	rpe.state = passEnded
	owner := rpe.enc
	rpe.mu.Unlock()

	owner.clearOpenPass()
	return nil
}

// Release releases the render pass encoder.
//
// Releasing an already-ended or already-released pass is safe and the native
// release function is invoked at most once. Releasing a pass that was never
// End-ed is also safe from a memory standpoint, but note that wgpu-native
// keeps the parent encoder "locked" until the pass is ended: the documented
// frame flow is End followed by Release.
func (rpe *RenderPassEncoder) Release() {
	if rpe == nil {
		return
	}
	rpe.mu.Lock()
	if rpe.handle == 0 {
		rpe.mu.Unlock()
		return
	}
	handle := rpe.handle
	ended := rpe.state == passEnded
	owner := rpe.enc
	rpe.handle = 0
	rpe.state = passEnded
	rpe.mu.Unlock()

	// Only an ended pass truly unlocks the encoder in wgpu-native. The
	// encoder marker is cleared in both cases so the Go-side state cannot
	// reference a freed pass.
	if ended {
		owner.clearOpenPass()
	}
	untrackResource(handle)
	procRenderPassEncoderRelease.Call(handle) //nolint:errcheck
}

// Handle returns the underlying handle. For advanced use only.
// Returns 0 for a nil or released pass.
func (rpe *RenderPassEncoder) Handle() uintptr {
	if rpe == nil {
		return 0
	}
	rpe.mu.Lock()
	defer rpe.mu.Unlock()
	return rpe.handle
}
