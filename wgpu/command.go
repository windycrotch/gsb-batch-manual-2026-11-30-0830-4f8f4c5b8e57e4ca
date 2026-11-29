package wgpu

import (
	"unsafe"

	"github.com/gogpu/gputypes"
)

// CommandEncoderDescriptor describes a command encoder to create.
type CommandEncoderDescriptor struct {
	Label string
}

// commandEncoderDescriptorWire is the FFI-compatible C-layout struct for wgpu-native.
// nextInChain(8)+label(16) = 24 bytes.
type commandEncoderDescriptorWire struct {
	NextInChain uintptr    // *ChainedStruct
	Label       StringView // 16 bytes
}

// CommandBufferDescriptor describes a command buffer.
type CommandBufferDescriptor struct {
	NextInChain uintptr // *ChainedStruct
	Label       StringView
}

// ComputePassTimestampWrites is a deprecated alias for PassTimestampWrites.
// Deprecated: Use PassTimestampWrites. Renamed in wgpu-native v29.
type ComputePassTimestampWrites = PassTimestampWrites

// computePassDescriptorWire is the native FFI structure for ComputePassDescriptor.
// v29: timestampWrites field is *WGPUPassTimestampWrites (unified, not separate ComputePassTimestampWrites).
type computePassDescriptorWire struct {
	nextInChain     uintptr    // 8 bytes
	label           StringView // 16 bytes
	timestampWrites uintptr    // 8 bytes (*passTimestampWrites, nullable)
}

// ComputePassDescriptor describes a compute pass (user-facing API).
type ComputePassDescriptor struct {
	Label           string
	TimestampWrites *PassTimestampWrites // optional; use PassTimestampWrites (was ComputePassTimestampWrites)
}

// CreateCommandEncoder creates a command encoder.
// Returns an error if the FFI call fails or the device is nil.
func (d *Device) CreateCommandEncoder(desc *CommandEncoderDescriptor) (*CommandEncoder, error) {
	if err := checkInit(); err != nil {
		return nil, err
	}
	if d == nil || d.handle == 0 {
		return nil, &WGPUError{Op: "CreateCommandEncoder", Message: "device is nil or released"}
	}
	var descPtr uintptr
	if desc != nil {
		wire := commandEncoderDescriptorWire{
			Label: stringToStringView(desc.Label),
		}
		descPtr = uintptr(unsafe.Pointer(&wire))
	}
	handle, _, _ := procDeviceCreateCommandEncoder.Call(
		d.handle,
		descPtr,
	)
	if handle == 0 {
		return nil, &WGPUError{Op: "CreateCommandEncoder", Message: "wgpu returned null handle"}
	}
	trackResource(handle, "CommandEncoder")
	return &CommandEncoder{handle: handle, state: encRecording}, nil
}

// BeginComputePass begins a compute pass.
// Returns an error if the FFI call fails, the encoder is nil/released/finished,
// or another pass is already active. Only one goroutine can successfully begin
// a pass on an encoder at a time.
func (enc *CommandEncoder) BeginComputePass(desc *ComputePassDescriptor) (*ComputePassEncoder, error) {
	if err := checkInit(); err != nil {
		return nil, err
	}
	const op = "BeginComputePass"
	handle, err := enc.beginPassLocked(op)
	if err != nil {
		return nil, err
	}

	var wireDesc computePassDescriptorWire
	var wireTimestamp passTimestampWrites
	var descPtr uintptr

	if desc != nil {
		wireDesc.nextInChain = 0
		if desc.Label != "" {
			labelBytes := []byte(desc.Label)
			wireDesc.label = StringView{
				Data:   uintptr(unsafe.Pointer(&labelBytes[0])),
				Length: uintptr(len(labelBytes)),
			}
		} else {
			wireDesc.label = EmptyStringView()
		}
		if desc.TimestampWrites != nil {
			wireTimestamp = passTimestampWrites{
				nextInChain:               0,
				querySet:                  desc.TimestampWrites.QuerySet.handle,
				beginningOfPassWriteIndex: desc.TimestampWrites.BeginningOfPassWriteIndex,
				endOfPassWriteIndex:       desc.TimestampWrites.EndOfPassWriteIndex,
			}
			wireDesc.timestampWrites = uintptr(unsafe.Pointer(&wireTimestamp))
		}
		descPtr = uintptr(unsafe.Pointer(&wireDesc))
	}

	passHandleNative, _, _ := procCommandEncoderBeginComputePass.Call(
		handle,
		descPtr,
	)
	if passHandleNative == 0 {
		enc.passBeginFailedLocked()
		return nil, &WGPUError{Op: op, Message: "wgpu returned null handle"}
	}
	pass := &ComputePassEncoder{handle: passHandleNative, state: passRecording, enc: enc}
	enc.passCreatedLocked()
	trackResource(passHandleNative, "ComputePassEncoder")
	return pass, nil
}

// CopyBufferToBuffer copies data between buffers.
// It returns an error when the encoder is released, finished, invalid, or has
// an active pass, or when either buffer argument is unusable.
func (enc *CommandEncoder) CopyBufferToBuffer(src *Buffer, srcOffset uint64, dst *Buffer, dstOffset uint64, size uint64) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "CopyBufferToBuffer"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	if src == nil || src.handle == 0 {
		enc.mu.Unlock()
		return lifecycleError(op, "source buffer is nil or released")
	}
	if dst == nil || dst.handle == 0 {
		enc.mu.Unlock()
		return lifecycleError(op, "destination buffer is nil or released")
	}
	procCommandEncoderCopyBufferToBuffer.Call( //nolint:errcheck
		handle,
		src.handle,
		uintptr(srcOffset),
		dst.handle,
		uintptr(dstOffset),
		uintptr(size),
	)
	enc.mu.Unlock()
	return nil
}

// ClearBuffer clears a region of a buffer to zeros.
// size = 0 means clear from offset to end of buffer.
// It returns an error when the encoder is no longer recordable or the buffer
// is unusable.
func (enc *CommandEncoder) ClearBuffer(buffer *Buffer, offset, size uint64) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "ClearBuffer"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	if buffer == nil || buffer.handle == 0 {
		enc.mu.Unlock()
		return lifecycleError(op, "buffer is nil or released")
	}
	procCommandEncoderClearBuffer.Call( //nolint:errcheck
		handle,
		buffer.handle,
		uintptr(offset),
		uintptr(size),
	)
	enc.mu.Unlock()
	return nil
}

// InsertDebugMarker inserts a single debug marker label.
// This is useful for GPU debugging tools to identify specific command points.
// It returns an error when the encoder is no longer recordable.
func (enc *CommandEncoder) InsertDebugMarker(markerLabel string) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "InsertDebugMarker"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	labelBytes := []byte(markerLabel)
	if len(labelBytes) == 0 {
		return lifecycleError(op, "marker label is empty")
	}
	label := StringView{
		Data:   uintptr(unsafe.Pointer(&labelBytes[0])),
		Length: uintptr(len(labelBytes)),
	}
	procCommandEncoderInsertDebugMarker.Call( //nolint:errcheck
		handle,
		uintptr(unsafe.Pointer(&label)),
	)
	return nil
}

// PushDebugGroup begins a labeled debug group.
// Use PopDebugGroup to end the group. Groups can be nested.
// It returns an error when the encoder is no longer recordable.
func (enc *CommandEncoder) PushDebugGroup(groupLabel string) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "PushDebugGroup"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	labelBytes := []byte(groupLabel)
	if len(labelBytes) == 0 {
		return lifecycleError(op, "group label is empty")
	}
	label := StringView{
		Data:   uintptr(unsafe.Pointer(&labelBytes[0])),
		Length: uintptr(len(labelBytes)),
	}
	procCommandEncoderPushDebugGroup.Call( //nolint:errcheck
		handle,
		uintptr(unsafe.Pointer(&label)),
	)
	return nil
}

// PopDebugGroup ends the current debug group.
// Must match a preceding PushDebugGroup call.
// It returns an error when the encoder is no longer recordable.
func (enc *CommandEncoder) PopDebugGroup() error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "PopDebugGroup"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	procCommandEncoderPopDebugGroup.Call(handle) //nolint:errcheck
	return nil
}

// CopyBufferToTexture copies data from a buffer to a texture using low-level wire types.
// It returns an error when the encoder is no longer recordable or an argument is nil.
func (enc *CommandEncoder) CopyBufferToTexture(source *TexelCopyBufferInfo, destination *TexelCopyTextureInfo, copySize *gputypes.Extent3D) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "CopyBufferToTexture"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	if source == nil || destination == nil || copySize == nil {
		return lifecycleError(op, "source, destination and copySize must not be nil")
	}
	procCommandEncoderCopyBufferToTexture.Call( //nolint:errcheck
		handle,
		uintptr(unsafe.Pointer(source)),
		uintptr(unsafe.Pointer(destination)),
		uintptr(unsafe.Pointer(copySize)),
	)
	return nil
}

// CopyTextureToBuffer copies data from a texture to a buffer.
// Accepts gogpu/wgpu-compatible types: src *Texture, dst *Buffer, regions []BufferTextureCopy.
// Each region specifies the buffer layout, texture subresource origin, and copy extent.
// It returns an error when the encoder is no longer recordable or an argument is invalid.
func (enc *CommandEncoder) CopyTextureToBuffer(src *Texture, dst *Buffer, regions []BufferTextureCopy) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "CopyTextureToBuffer"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	if src == nil || src.handle == 0 {
		return lifecycleError(op, "source texture is nil or released")
	}
	if dst == nil || dst.handle == 0 {
		return lifecycleError(op, "destination buffer is nil or released")
	}
	if len(regions) == 0 {
		return lifecycleError(op, "no copy regions provided")
	}
	for i := range regions {
		r := &regions[i]
		srcWire := r.TextureBase.toWire()
		dstWire := TexelCopyBufferInfo{
			Layout: TexelCopyBufferLayout{
				Offset:       r.BufferLayout.Offset,
				BytesPerRow:  r.BufferLayout.BytesPerRow,
				RowsPerImage: r.BufferLayout.RowsPerImage,
			},
			Buffer: dst.handle,
		}
		size := r.Size
		procCommandEncoderCopyTextureToBuffer.Call( //nolint:errcheck
			handle,
			uintptr(unsafe.Pointer(&srcWire)),
			uintptr(unsafe.Pointer(&dstWire)),
			uintptr(unsafe.Pointer(&size)),
		)
	}
	return nil
}

// CopyTextureToBufferRaw copies data from a texture to a buffer using low-level wire types.
// Prefer [CopyTextureToBuffer] for new code.
// It returns an error when the encoder is no longer recordable or an argument is nil.
func (enc *CommandEncoder) CopyTextureToBufferRaw(source *TexelCopyTextureInfo, destination *TexelCopyBufferInfo, copySize *gputypes.Extent3D) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "CopyTextureToBufferRaw"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	if source == nil || destination == nil || copySize == nil {
		return lifecycleError(op, "source, destination and copySize must not be nil")
	}
	procCommandEncoderCopyTextureToBuffer.Call( //nolint:errcheck
		handle,
		uintptr(unsafe.Pointer(source)),
		uintptr(unsafe.Pointer(destination)),
		uintptr(unsafe.Pointer(copySize)),
	)
	return nil
}

// CopyTextureToTexture copies data from one texture to another.
// Accepts gogpu/wgpu-compatible types: src *Texture, dst *Texture, regions []TextureCopy.
// Each region specifies the source and destination subresource origins and copy extent.
// It returns an error when the encoder is no longer recordable or an argument is invalid.
func (enc *CommandEncoder) CopyTextureToTexture(src, dst *Texture, regions []TextureCopy) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "CopyTextureToTexture"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	if src == nil || src.handle == 0 {
		return lifecycleError(op, "source texture is nil or released")
	}
	if dst == nil || dst.handle == 0 {
		return lifecycleError(op, "destination texture is nil or released")
	}
	if len(regions) == 0 {
		return lifecycleError(op, "no copy regions provided")
	}
	for i := range regions {
		r := &regions[i]
		srcWire := r.Source.toWire()
		dstWire := r.Destination.toWire()
		size := r.Size
		procCommandEncoderCopyTextureToTexture.Call( //nolint:errcheck
			handle,
			uintptr(unsafe.Pointer(&srcWire)),
			uintptr(unsafe.Pointer(&dstWire)),
			uintptr(unsafe.Pointer(&size)),
		)
	}
	return nil
}

// CopyTextureToTextureRaw copies data from one texture to another using low-level wire types.
// Prefer [CopyTextureToTexture] for new code.
// It returns an error when the encoder is no longer recordable or an argument is nil.
func (enc *CommandEncoder) CopyTextureToTextureRaw(source *TexelCopyTextureInfo, destination *TexelCopyTextureInfo, copySize *gputypes.Extent3D) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "CopyTextureToTextureRaw"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	if source == nil || destination == nil || copySize == nil {
		return lifecycleError(op, "source, destination and copySize must not be nil")
	}
	procCommandEncoderCopyTextureToTexture.Call( //nolint:errcheck
		handle,
		uintptr(unsafe.Pointer(source)),
		uintptr(unsafe.Pointer(destination)),
		uintptr(unsafe.Pointer(copySize)),
	)
	return nil
}

// Finish finishes recording and returns a command buffer.
// The optional desc argument allows setting a label; pass nothing for defaults.
// This variadic signature matches the gogpu/wgpu API for compatibility.
//
// Lifecycle semantics:
//   - A successful Finish moves the encoder to the finished state; every later
//     recording call, pass begin or Finish on the same encoder returns an error.
//   - A failed Finish moves the encoder to a permanent invalid state. No
//     half-finished command buffer is ever returned, and retrying Finish (or
//     any other recording call) yields a recognizable error. Create a new
//     encoder to recover.
//   - Finishing while a pass is still open is rejected before reaching native
//     code (wgpu-native aborts the process for it).
//   - Concurrent Finish calls serialize: exactly one can succeed.
func (enc *CommandEncoder) Finish(desc ...*CommandBufferDescriptor) (*CommandBuffer, error) {
	if err := checkInit(); err != nil {
		return nil, err
	}
	const op = "CommandEncoder.Finish"
	if enc == nil {
		return nil, lifecycleError(op, "encoder is nil")
	}
	enc.mu.Lock()
	switch {
	case enc.handle == 0 || enc.state == encReleased:
		enc.mu.Unlock()
		return nil, lifecycleError(op, "encoder is nil or released")
	case enc.state == encFinished:
		enc.mu.Unlock()
		return nil, lifecycleError(op, "encoder has already been finished")
	case enc.state == encInvalid:
		enc.mu.Unlock()
		return nil, lifecycleError(op, "encoder is invalid after a failed Finish; create a new encoder")
	case enc.openPass:
		enc.mu.Unlock()
		return nil, lifecycleError(op, "a pass is still active; end it before finishing the encoder")
	}

	var descPtr uintptr
	if len(desc) > 0 && desc[0] != nil {
		descPtr = uintptr(unsafe.Pointer(desc[0]))
	}
	handle, _, _ := procCommandEncoderFinish.Call(
		enc.handle,
		descPtr,
	)
	if handle == 0 {
		// Native failure: enter the invalid state deterministically. No
		// command buffer is produced, so there is nothing half-finished to
		// clean up on the Go side.
		enc.state = encInvalid
		enc.mu.Unlock()
		return nil, &WGPUError{Op: op, Message: "wgpu returned null handle; encoder is now invalid"}
	}
	enc.state = encFinished
	enc.mu.Unlock()
	trackResource(handle, "CommandBuffer")
	return &CommandBuffer{handle: handle}, nil
}

// Release releases the command encoder.
// It is safe to call multiple times, concurrently with other methods, and
// while a pass is still open: repeated calls are no-ops and the native
// release function is invoked at most once. A released encoder rejects every
// further recording call with an error.
func (enc *CommandEncoder) Release() {
	if enc == nil {
		return
	}
	enc.mu.Lock()
	if enc.handle == 0 {
		enc.mu.Unlock()
		return
	}
	handle := enc.handle
	enc.handle = 0
	enc.state = encReleased
	enc.openPass = false
	enc.mu.Unlock()

	untrackResource(handle)
	procCommandEncoderRelease.Call(handle) //nolint:errcheck
}

// WriteTimestamp writes a timestamp to a query.
// Note: This is a wgpu-native extension. Prefer pass-level timestamps
// via RenderPassTimestampWrites or ComputePassTimestampWrites when possible.
// It returns an error when the encoder is no longer recordable or the query is unusable.
func (enc *CommandEncoder) WriteTimestamp(querySet *QuerySet, queryIndex uint32) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "WriteTimestamp"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	if querySet == nil || querySet.handle == 0 {
		return lifecycleError(op, "query set is nil or released")
	}
	procCommandEncoderWriteTimestamp.Call( //nolint:errcheck
		handle,
		querySet.handle,
		uintptr(queryIndex),
	)
	return nil
}

// ResolveQuerySet resolves query results to a buffer.
// The buffer must have BufferUsageQueryResolve usage.
// It returns an error when the encoder is no longer recordable or an argument is unusable.
func (enc *CommandEncoder) ResolveQuerySet(querySet *QuerySet, firstQuery, queryCount uint32, destination *Buffer, destinationOffset uint64) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "ResolveQuerySet"
	handle, err := enc.checkRecordable(op)
	if err != nil {
		return err
	}
	defer enc.mu.Unlock()
	if querySet == nil || querySet.handle == 0 {
		return lifecycleError(op, "query set is nil or released")
	}
	if destination == nil || destination.handle == 0 {
		return lifecycleError(op, "destination buffer is nil or released")
	}
	procCommandEncoderResolveQuerySet.Call( //nolint:errcheck
		handle,
		querySet.handle,
		uintptr(firstQuery),
		uintptr(queryCount),
		destination.handle,
		uintptr(destinationOffset),
	)
	return nil
}

// Handle returns the underlying handle. For advanced use only.
// Returns 0 for a nil or released encoder.
func (enc *CommandEncoder) Handle() uintptr {
	if enc == nil {
		return 0
	}
	enc.mu.Lock()
	defer enc.mu.Unlock()
	return enc.handle
}

// SetPipeline sets the compute pipeline.
// It returns an error when the pass has ended or been released.
func (cpe *ComputePassEncoder) SetPipeline(pipeline *ComputePipeline) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "ComputePassEncoder.SetPipeline"
	if cpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&cpe.mu, cpe.state, cpe.handle, op); err != nil {
		return err
	}
	defer cpe.mu.Unlock()
	if pipeline == nil || pipeline.handle == 0 {
		return lifecycleError(op, "pipeline is nil or released")
	}
	procComputePassEncoderSetPipeline.Call( //nolint:errcheck
		cpe.handle,
		pipeline.handle,
	)
	return nil
}

// SetBindGroup sets a bind group.
// It returns an error when the pass has ended or been released.
func (cpe *ComputePassEncoder) SetBindGroup(groupIndex uint32, group *BindGroup, dynamicOffsets []uint32) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "ComputePassEncoder.SetBindGroup"
	if cpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&cpe.mu, cpe.state, cpe.handle, op); err != nil {
		return err
	}
	defer cpe.mu.Unlock()
	if group == nil || group.handle == 0 {
		return lifecycleError(op, "bind group is nil or released")
	}
	var offsetsPtr uintptr
	offsetCount := uintptr(0)
	if len(dynamicOffsets) > 0 {
		offsetsPtr = uintptr(unsafe.Pointer(&dynamicOffsets[0]))
		offsetCount = uintptr(len(dynamicOffsets))
	}
	procComputePassEncoderSetBindGroup.Call( //nolint:errcheck
		cpe.handle,
		uintptr(groupIndex),
		group.handle,
		offsetCount,
		offsetsPtr,
	)
	return nil
}

// DispatchWorkgroups dispatches compute work.
// It returns an error when the pass has ended or been released.
func (cpe *ComputePassEncoder) DispatchWorkgroups(x, y, z uint32) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "ComputePassEncoder.DispatchWorkgroups"
	if cpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&cpe.mu, cpe.state, cpe.handle, op); err != nil {
		return err
	}
	defer cpe.mu.Unlock()
	procComputePassEncoderDispatchWorkgroups.Call( //nolint:errcheck
		cpe.handle,
		uintptr(x),
		uintptr(y),
		uintptr(z),
	)
	return nil
}

// DispatchWorkgroupsIndirect dispatches compute work using parameters from a GPU buffer.
// indirectBuffer must contain a DispatchIndirectArgs structure:
//   - workgroupCountX (uint32)
//   - workgroupCountY (uint32)
//   - workgroupCountZ (uint32)
//
// It returns an error when the pass has ended, been released, or the buffer is unusable.
func (cpe *ComputePassEncoder) DispatchWorkgroupsIndirect(indirectBuffer *Buffer, indirectOffset uint64) error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "ComputePassEncoder.DispatchWorkgroupsIndirect"
	if cpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	if err := passCheckRecordable(&cpe.mu, cpe.state, cpe.handle, op); err != nil {
		return err
	}
	defer cpe.mu.Unlock()
	if indirectBuffer == nil || indirectBuffer.handle == 0 {
		return lifecycleError(op, "indirect buffer is nil or released")
	}
	procComputePassEncoderDispatchWorkgroupsIndirect.Call( //nolint:errcheck
		cpe.handle,
		indirectBuffer.handle,
		uintptr(indirectOffset),
	)
	return nil
}

// End ends the compute pass.
//
// After a successful End the pass stays recordable=false: every recording
// method and a second End call return an identifiable error. Ending an
// already-ended or released pass also returns an error instead of being
// silently ignored. Concurrent End calls serialize so that exactly one
// succeeds.
func (cpe *ComputePassEncoder) End() error {
	if err := checkInit(); err != nil {
		return err
	}
	const op = "ComputePassEncoder.End"
	if cpe == nil {
		return lifecycleError(op, "pass is nil")
	}
	cpe.mu.Lock()
	switch {
	case cpe.handle == 0:
		cpe.mu.Unlock()
		return lifecycleError(op, "pass is released")
	case cpe.state == passEnded:
		cpe.mu.Unlock()
		return lifecycleError(op, "pass has already ended")
	}
	procComputePassEncoderEnd.Call(cpe.handle) //nolint:errcheck
	cpe.state = passEnded
	owner := cpe.enc
	cpe.mu.Unlock()

	owner.clearOpenPass()
	return nil
}

// Release releases the compute pass encoder.
//
// Releasing an already-ended or already-released pass is safe and the native
// release function is invoked at most once. Releasing a pass that was never
// End-ed is also safe from a memory standpoint, but note that wgpu-native
// keeps the parent encoder "locked" until the pass is ended: the documented
// frame flow is End followed by Release.
func (cpe *ComputePassEncoder) Release() {
	if cpe == nil {
		return
	}
	cpe.mu.Lock()
	if cpe.handle == 0 {
		cpe.mu.Unlock()
		return
	}
	handle := cpe.handle
	ended := cpe.state == passEnded
	owner := cpe.enc
	cpe.handle = 0
	cpe.state = passEnded
	cpe.mu.Unlock()

	// Only an ended pass truly unlocks the encoder in wgpu-native. The
	// encoder marker is cleared in both cases so the Go-side state cannot
	// reference a freed pass.
	if ended {
		owner.clearOpenPass()
	}
	untrackResource(handle)
	procComputePassEncoderRelease.Call(handle) //nolint:errcheck
}

// Handle returns the underlying handle. For advanced use only.
// Returns 0 for a nil or released pass.
func (cpe *ComputePassEncoder) Handle() uintptr {
	if cpe == nil {
		return 0
	}
	cpe.mu.Lock()
	defer cpe.mu.Unlock()
	return cpe.handle
}

// Submit submits command buffers for execution.
// Returns the submission index (uint64) and nil on success. The submission
// index can be used with Device.Poll to track when work completes.
//
// Submit fails (and never reaches native code) when:
//   - the queue is nil or released,
//   - any command buffer is nil, has a zero handle, or has already been
//     released.
//
// Because every buffer in the batch is validated before the native submission
// call, an invalid buffer can never cause a partial submission: either the
// whole batch is submitted or none of it is. A native failure is likewise
// reported as an error rather than a bogus success index.
//
// An empty submission is valid and returns (0, nil).
func (q *Queue) Submit(commands ...*CommandBuffer) (uint64, error) {
	if err := checkInit(); err != nil {
		return 0, err
	}
	const op = "Queue.Submit"
	if q == nil || q.handle == 0 {
		return 0, lifecycleError(op, "queue is nil or released")
	}
	if len(commands) == 0 {
		return 0, nil
	}
	handles := make([]uintptr, len(commands))
	for i, cmd := range commands {
		if cmd == nil {
			return 0, lifecycleError(op, "command buffer at index is nil")
		}
		cmd.mu.Lock()
		if cmd.handle == 0 {
			cmd.mu.Unlock()
			return 0, lifecycleError(op, "command buffer has a zero handle or was released")
		}
		handles[i] = cmd.handle
		cmd.mu.Unlock()
	}
	// wgpuQueueSubmitForIndex is a wgpu-native extension that returns WGPUSubmissionIndex (uint64).
	// This enables callers to poll for GPU completion of a specific submission.
	submissionIndex, _, callErr := procQueueSubmitForIndex.Call(
		q.handle,
		uintptr(len(handles)),
		uintptr(unsafe.Pointer(&handles[0])),
	)
	if isNativeCallFailure(callErr) {
		return 0, &WGPUError{Op: op, Message: "native submission failed: " + callErr.Error()}
	}
	return uint64(submissionIndex), nil
}

// isNativeCallFailure reports whether a Proc.Call error represents a real
// native failure. Platform implementations distinguish the Windows zero
// syscall.Errno (ERROR_SUCCESS) from genuine failures; on Unix the goffi
// loader only returns non-nil errors for real failures.
func isNativeCallFailure(err error) bool {
	if err == nil {
		return false
	}
	return isNonZeroErrno(err)
}

// GetTimestampPeriod returns the duration of one GPU timestamp tick in
// nanoseconds, as reported by wgpu-native. It returns zero for a nil or
// released queue, or when the native call is unavailable.
func (q *Queue) GetTimestampPeriod() float32 {
	if q == nil || q.handle == 0 {
		return 0
	}
	if procQueueGetTimestampPeriod == nil {
		return 0
	}

	proc, ok := procQueueGetTimestampPeriod.(float32Proc)
	if !ok {
		return 0
	}
	period, err := proc.CallFloat32(q.handle)
	if err != nil {
		return 0
	}
	return period
}

// Release releases the command buffer.
// Repeated releases are safe: the native release function is invoked at most
// once and Release never panics.
func (cb *CommandBuffer) Release() {
	if cb == nil {
		return
	}
	cb.mu.Lock()
	if cb.handle == 0 {
		cb.mu.Unlock()
		return
	}
	handle := cb.handle
	cb.handle = 0
	cb.mu.Unlock()

	untrackResource(handle)
	procCommandBufferRelease.Call(handle) //nolint:errcheck
}

// Handle returns the underlying handle. For advanced use only.
// Returns 0 for a nil or released command buffer.
func (cb *CommandBuffer) Handle() uintptr {
	if cb == nil {
		return 0
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.handle
}
