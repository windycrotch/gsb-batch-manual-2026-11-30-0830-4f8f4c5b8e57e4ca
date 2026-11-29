// SPDX-License-Identifier: LGPL-2.1-or-later

package pcm

import (
	"bytes"
	"errors"
	"io"
	"testing"

	aac "github.com/tphakala/go-aac"
	"github.com/tphakala/go-aac/internal/dec"
)

// TestResetNilClearsAndLatches pins the "Reset failure leaves no stale state"
// contract for the nil-reader arm specifically. Reset(nil) is a failure like any
// other, so a pooled decoder must end with zeroed Info, no buffered PCM left
// over from the previous stream, and a latched terminal error that Read and
// WriteTo reproduce instead of continuing to decode the old reader.
func TestResetNilClearsAndLatches(t *testing.T) {
	data := loadStream(t, streamMono)
	d, err := NewDecoder(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	// Read a few bytes so d.pending holds unread PCM; a Reset that leaves it
	// behind would leak the previous stream's audio into the next decode.
	if _, err := d.Read(make([]byte, 64)); err != nil {
		t.Fatal(err)
	}

	if rerr := d.Reset(nil); rerr == nil {
		t.Fatal("Reset(nil) returned nil, want an error")
	}
	if got := d.Info(); got != (Info{}) {
		t.Fatalf("Info after failed Reset(nil) = %+v, want the zero value", got)
	}
	// Read and WriteTo must both surface the latched failure, never decode.
	if n, rerr := d.Read(make([]byte, 64)); n != 0 || rerr == nil {
		t.Fatalf("Read after failed Reset(nil) = (%d, %v), want (0, error)", n, rerr)
	}
	var out bytes.Buffer
	if _, werr := d.WriteTo(&out); werr == nil {
		t.Fatal("WriteTo after failed Reset(nil) returned nil, want the latched error")
	}
	if out.Len() != 0 {
		t.Fatalf("WriteTo after failed Reset(nil) emitted %d bytes, want 0", out.Len())
	}
}

// TestResetFailureClearsInfoAndRecovers covers the raw-config failure arm: a
// Reset with an AudioSpecificConfig this decoder rejects must zero Info, latch,
// and then recover cleanly when a later Reset succeeds. A pooled decoder reused
// across clips depends on this: a failed re-arm must not poison the next one.
func TestResetFailureClearsInfoAndRecovers(t *testing.T) {
	data := loadStream(t, streamMono)
	d, err := NewDecoder(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Read(make([]byte, 64)); err != nil {
		t.Fatal(err)
	}

	// A one-byte ASC is truncated, so the raw re-arm fails.
	if rerr := d.Reset(bytes.NewReader(data), WithRawStream([]byte{0x00})); !errors.Is(rerr, ErrCorruptStream) {
		t.Fatalf("Reset with a truncated ASC = %v, want ErrCorruptStream", rerr)
	}
	if got := d.Info(); got != (Info{}) {
		t.Fatalf("Info after failed Reset = %+v, want the zero value", got)
	}
	if _, werr := d.WriteTo(io.Discard); werr == nil {
		t.Fatal("WriteTo after failed Reset returned nil, want the latched error")
	}

	// A successful Reset must clear the latch and decode the new stream exactly
	// as a fresh decoder would.
	if err := d.Reset(bytes.NewReader(data)); err != nil {
		t.Fatalf("recovery Reset: %v", err)
	}
	if got, want := d.Info(), wantInfo(t, data); got != want {
		t.Fatalf("Info after recovery Reset = %+v, want %+v", got, want)
	}
	want, err := decodeAll(t, data)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo after recovery Reset: %v", err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("recovery decode differs: got %d bytes, want %d", out.Len(), len(want))
	}
}

// TestPooledResetAcrossStreams pins that one Decoder, re-armed with Reset across
// streams of different sample rate and channel count, reports each stream's Info
// and decodes each byte-identically to a fresh decoder. It is the pool-reuse
// contract: the internal decoder and buffers are reused, but no configuration or
// pending PCM from the previous stream survives.
func TestPooledResetAcrossStreams(t *testing.T) {
	names := []string{streamMono, streamStereo, streamCRC, "pns_m48_24k", "pulse_m48", "hs_s96_192k"}
	// A partially read source, then a Reset, exercises the pending-buffer path:
	// whatever was decoded but not yet delivered must be dropped, not replayed.
	const preRead = 7
	type ref struct {
		info Info
		pcm  []byte
	}
	refs := make(map[string]ref, len(names))
	for _, n := range names {
		data := loadStream(t, n)
		want, err := decodeAll(t, data)
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		refs[n] = ref{info: wantInfo(t, data), pcm: want}
	}

	var d Decoder
	for round := range 2 {
		for _, n := range names {
			data := loadStream(t, n)
			if err := d.Reset(bytes.NewReader(data)); err != nil {
				t.Fatalf("round %d %s Reset: %v", round, n, err)
			}
			if got := d.Info(); got != refs[n].info {
				t.Fatalf("round %d %s Info = %+v, want %+v", round, n, got, refs[n].info)
			}
			// Consume a ragged prefix so Reset later has pending PCM to discard.
			if _, err := d.Read(make([]byte, preRead)); err != nil {
				t.Fatalf("round %d %s partial Read: %v", round, n, err)
			}
			var out bytes.Buffer
			if _, err := d.WriteTo(&out); err != nil {
				t.Fatalf("round %d %s WriteTo: %v", round, n, err)
			}
			if !bytes.Equal(out.Bytes(), refs[n].pcm[preRead:]) {
				t.Fatalf("round %d %s: decode after a %d-byte prefix differs (%d vs %d bytes)",
					round, n, preRead, out.Len(), len(refs[n].pcm)-preRead)
			}
		}
	}
}

// TestLatchedErrorStableAcrossReads pins that a terminal error is latched and
// reproduced on every later Read and WriteTo, including a zero-length Read,
// until a successful Reset. The zero-length Read is the subtle case: it must not
// short-circuit to (0, nil) and let a caller's drain loop spin forever.
func TestLatchedErrorStableAcrossReads(t *testing.T) {
	data := loadStream(t, streamMono)
	// Truncate part-way through the final frame's header: a deterministic
	// ErrCorruptStream, never a clean end.
	trunc := data[:lastFrameStart(t, data)+3]
	d, err := NewDecoder(bytes.NewReader(trunc))
	if err != nil {
		t.Fatal(err)
	}
	_, first := d.WriteTo(io.Discard)
	if !errors.Is(first, ErrCorruptStream) {
		t.Fatalf("first WriteTo = %v, want ErrCorruptStream", first)
	}
	for i := range 3 {
		if n, rerr := d.Read(make([]byte, 128)); n != 0 || !errors.Is(rerr, ErrCorruptStream) {
			t.Fatalf("Read %d after a terminal error = (%d, %v), want (0, ErrCorruptStream)", i, n, rerr)
		}
		if n, rerr := d.Read(nil); n != 0 || !errors.Is(rerr, ErrCorruptStream) {
			t.Fatalf("zero-length Read %d after a terminal error = (%d, %v), want (0, ErrCorruptStream)", i, n, rerr)
		}
		if _, werr := d.WriteTo(io.Discard); !errors.Is(werr, ErrCorruptStream) {
			t.Fatalf("WriteTo %d after a terminal error = %v, want ErrCorruptStream", i, werr)
		}
	}
	// Only a successful Reset clears the latch.
	if err := d.Reset(bytes.NewReader(data)); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	want, err := decodeAll(t, data)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo after Reset: %v", err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("decode after Reset differs: got %d bytes, want %d", out.Len(), len(want))
	}
}

// TestTerminalErrorThenResetNewStream decodes a stream that ends in a terminal
// error, then Resets to a stream of a different configuration. The post-Reset
// decode must match a fresh decoder's: the failed stream's configuration and
// any internal decoder state must not carry across the Reset.
func TestTerminalErrorThenResetNewStream(t *testing.T) {
	bad := loadStream(t, streamMono)
	badData := bad[:lastFrameStart(t, bad)+3] // cut inside the final header

	next := loadStream(t, streamStereo)
	wantNext, err := decodeAll(t, next)
	if err != nil {
		t.Fatal(err)
	}

	d, err := NewDecoder(bytes.NewReader(badData))
	if err != nil {
		t.Fatal(err)
	}
	if _, werr := d.WriteTo(io.Discard); !errors.Is(werr, ErrCorruptStream) {
		t.Fatalf("truncated stream WriteTo = %v, want ErrCorruptStream", werr)
	}

	if err := d.Reset(bytes.NewReader(next)); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if got, want := d.Info(), wantInfo(t, next); got != want {
		t.Fatalf("Info after Reset = %+v, want %+v", got, want)
	}
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo after Reset: %v", err)
	}
	if !bytes.Equal(out.Bytes(), wantNext) {
		t.Fatalf("post-Reset decode differs: got %d bytes, want %d", out.Len(), len(wantNext))
	}
}

// TestTransportErrorSurfacedAndLatched pins that a genuine underlying-reader
// failure is surfaced unchanged rather than relabeled as ErrCorruptStream or a
// clean end, and that it is then latched like any other terminal error: every
// later Read and WriteTo reproduces the same transport error until a successful
// Reset. A caller must be able to tell a dropped transport from bad audio.
func TestTransportErrorSurfacedAndLatched(t *testing.T) {
	data := loadStream(t, streamMono)
	offs := frameOffsets(t, data)
	if len(offs) < 3 {
		t.Skipf("need >=3 frames, have %d", len(offs))
	}
	// Fail mid-way through an interior frame's payload, so the error lands in the
	// body read rather than at a header peek.
	failAt := offs[2] + 20
	d, err := NewDecoder(&errReader{data: data, fail: failAt})
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	_, werr := d.WriteTo(io.Discard)
	if !errors.Is(werr, errBoom) {
		t.Fatalf("WriteTo = %v, want the underlying transport error surfaced", werr)
	}
	if errors.Is(werr, ErrCorruptStream) || errors.Is(werr, io.EOF) {
		t.Fatalf("transport error was relabeled: %v", werr)
	}
	for i := range 3 {
		if _, rerr := d.Read(make([]byte, 128)); !errors.Is(rerr, errBoom) {
			t.Fatalf("Read %d after the transport error = %v, want errBoom", i, rerr)
		}
		if _, rerr := d.Read(nil); !errors.Is(rerr, errBoom) {
			t.Fatalf("zero-length Read %d after the transport error = %v, want errBoom", i, rerr)
		}
		if _, rerr := d.WriteTo(io.Discard); !errors.Is(rerr, errBoom) {
			t.Fatalf("WriteTo %d after the transport error = %v, want errBoom", i, rerr)
		}
	}
	// A successful Reset to a healthy source clears the latch.
	if err := d.Reset(bytes.NewReader(data)); err != nil {
		t.Fatalf("Reset after transport error: %v", err)
	}
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo after Reset: %v", err)
	}
	want, err := decodeAll(t, data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("decode after Reset differs: got %d bytes, want %d", out.Len(), len(want))
	}
}

// TestPooledRawResetAcrossStreams is the raw-stream sibling of
// TestPooledResetAcrossStreams: one Decoder re-armed with WithRawStream across
// streams of different configuration must report each ASC's Info and decode each
// byte-identically to a fresh decoder, proving ResetRaw reuses the internal
// decoder without carrying the previous stream's configuration or overlap state.
func TestPooledRawResetAcrossStreams(t *testing.T) {
	cfgs := []Config{
		{SampleRate: 48000, BitDepth: 16, Channels: 1, Bitrate: 96000},
		{SampleRate: 44100, BitDepth: 16, Channels: 2, Bitrate: 128000},
	}
	type ref struct {
		asc    []byte
		stream []byte
		info   Info
		pcm    []byte
	}
	refs := make([]ref, len(cfgs))
	for i, cfg := range cfgs {
		aus, _ := collectAUs(t, cfg, testPCM(4500, cfg), 0)
		fe, err := NewFrameEncoder(cfg)
		if err != nil {
			t.Fatalf("NewFrameEncoder: %v", err)
		}
		asc := fe.AudioSpecificConfig()
		stream := lengthPrefix(aus)

		d, err := NewDecoder(bytes.NewReader(stream), WithRawStream(asc))
		if err != nil {
			t.Fatalf("cfg %d NewDecoder: %v", i, err)
		}
		var buf bytes.Buffer
		if _, err := d.WriteTo(&buf); err != nil {
			t.Fatalf("cfg %d WriteTo: %v", i, err)
		}
		refs[i] = ref{asc: asc, stream: stream, info: d.Info(), pcm: buf.Bytes()}
	}

	var d Decoder
	for round := range 2 {
		for i, r := range refs {
			if err := d.Reset(bytes.NewReader(r.stream), WithRawStream(r.asc)); err != nil {
				t.Fatalf("round %d cfg %d Reset: %v", round, i, err)
			}
			if got := d.Info(); got != r.info {
				t.Fatalf("round %d cfg %d Info = %+v, want %+v", round, i, got, r.info)
			}
			var out bytes.Buffer
			if _, err := d.WriteTo(&out); err != nil {
				t.Fatalf("round %d cfg %d WriteTo: %v", round, i, err)
			}
			if !bytes.Equal(out.Bytes(), r.pcm) {
				t.Fatalf("round %d cfg %d decode differs: got %d bytes, want %d", round, i, out.Len(), len(r.pcm))
			}
		}
	}
}

// wantInfo returns the Info a fresh decoder reports for an in-memory ADTS
// stream, the reference for the Reset tests.
func wantInfo(t *testing.T, data []byte) Info {
	t.Helper()
	d, err := NewDecoder(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("fresh NewDecoder: %v", err)
	}
	return d.Info()
}

// setFrameLength rewrites the 13-bit aac_frame_length of the ADTS frame whose
// header starts at off. The bits straddle bytes 3..5 of the header (low 2 bits,
// then 8, then the high 3).
func setFrameLength(b []byte, off, n int) {
	b[off+3] = (b[off+3] & 0xFC) | byte(n>>11)
	b[off+4] = byte(n >> 3)
	b[off+5] = (b[off+5] & 0x1F) | byte((n&7)<<5)
}

// TestResyncAfterMangledFrameLength corrupts an interior frame's declared
// length to a short value, so the framer resumes in the middle of that frame's
// payload. It must resync to the following real frame rather than lock onto a
// stray 0xFFF: every emitted frame must be a whole-frame suffix of the clean
// decode and the stream must terminate with a defined error or EOF, never a
// silent desync that emits wrong PCM as if it were clean.
func TestResyncAfterMangledFrameLength(t *testing.T) {
	for _, name := range []string{streamMono, streamStereo} {
		t.Run(name, func(t *testing.T) {
			data := loadStream(t, name)
			offs := frameOffsets(t, data)
			if len(offs) < 5 {
				t.Skipf("need >=5 frames, have %d", len(offs))
			}
			clean, err := decodeAll(t, data)
			if err != nil {
				t.Fatalf("clean decode: %v", err)
			}
			d0, err := NewDecoder(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			frameBytes := 1024 * 2 * d0.Info().Channels

			h, err := dec.ParseADTSHeaderBytes(data[offs[1]:])
			if err != nil {
				t.Fatal(err)
			}
			// Shorten frame 1 so its claimed body stops inside its real payload.
			f := bytes.Clone(data)
			setFrameLength(f, offs[1], h.FrameLength-3)

			got, gerr := decodeAll(t, f)
			if gerr != nil && !errors.Is(gerr, ErrCorruptStream) && !errors.Is(gerr, io.EOF) {
				t.Fatalf("unexpected terminal error: %v", gerr)
			}
			if len(got)%frameBytes != 0 {
				t.Fatalf("emitted %d bytes, not a whole multiple of the %d-byte frame", len(got), frameBytes)
			}
			// The frames before frame 1 decode from untouched bytes, so the output
			// must be a byte-identical prefix of the clean decode.
			if !bytes.HasPrefix(clean, got) {
				t.Fatalf("emitted %d bytes that are not a prefix of the clean decode", len(got))
			}
			t.Logf("mangled frame length: emitted %d bytes (%d frames), terminal err = %v",
				len(got), len(got)/frameBytes, gerr)
		})
	}
}

// TestFalseSyncInsideIntactFramePayload plants an ADTS-looking header inside a
// frame payload while leaving the frame's declared length intact. The embedded
// bytes belong to the frame body, so the framer must consume them as payload and
// stay on the real frame grid; it must not treat the embedded header as a new
// frame boundary and emit frames from inside another frame's payload. The
// payload is genuinely corrupted by the splice, so frame 2 may fail to decode,
// but everything emitted before that must be a byte-identical prefix of the
// clean decode: a byte-exact prefix proves the framer never desynced.
func TestFalseSyncInsideIntactFramePayload(t *testing.T) {
	data := loadStream(t, streamStereo)
	offs := frameOffsets(t, data)
	if len(offs) < 4 {
		t.Skipf("need >=4 frames, have %d", len(offs))
	}
	d0, err := NewDecoder(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	clean, err := decodeAll(t, data)
	if err != nil {
		t.Fatalf("clean decode: %v", err)
	}
	frameBytes := 1024 * 2 * d0.Info().Channels

	// A header whose fields are all valid but whose frame body is not the
	// payload it sits in. FrameLength stays inside frame 2's real extent.
	falseHdr, err := aac.AppendADTSHeader(nil, 44100, 2, 30)
	if err != nil {
		t.Fatal(err)
	}
	f := bytes.Clone(data)
	copy(f[offs[2]+20:], falseHdr)

	got, gerr := decodeAll(t, f)
	if !bytes.HasPrefix(clean, got) {
		t.Fatalf("emitted %d bytes that are not a prefix of the clean decode: a false sync inside a payload desynced the framer",
			len(got))
	}
	if gerr != nil && !errors.Is(gerr, ErrCorruptStream) {
		t.Fatalf("terminal error = %v, want ErrCorruptStream for the corrupted payload", gerr)
	}
	t.Logf("false sync in payload: emitted %d bytes (%d frames), terminal err = %v",
		len(got), len(got)/frameBytes, gerr)
}

// TestTruncationMidFrameIsCorruptNotEOF cuts a frame at every offset between its
// header and its declared end. Each cut is a stream that ends mid-frame, which
// must be classified as ErrCorruptStream; a clean io.EOF there would hide a
// truncated final frame from a caller that trusts EOF.
func TestTruncationMidFrameIsCorruptNotEOF(t *testing.T) {
	data := loadStream(t, streamStereo)
	offs := frameOffsets(t, data)
	if len(offs) < 4 {
		t.Skipf("need >=4 frames, have %d", len(offs))
	}
	start := offs[2]
	h, err := dec.ParseADTSHeaderBytes(data[start:])
	if err != nil {
		t.Fatal(err)
	}
	for cut := start + 1; cut < start+h.FrameLength; cut++ {
		_, gerr := decodeAll(t, data[:cut])
		if gerr == nil {
			t.Fatalf("cut at %d (%d of %d frame bytes) returned a clean end, want ErrCorruptStream",
				cut, cut-start, h.FrameLength)
		}
		if !errors.Is(gerr, ErrCorruptStream) {
			t.Fatalf("cut at %d (%d of %d frame bytes) = %v, want ErrCorruptStream",
				cut, cut-start, h.FrameLength, gerr)
		}
	}
}
