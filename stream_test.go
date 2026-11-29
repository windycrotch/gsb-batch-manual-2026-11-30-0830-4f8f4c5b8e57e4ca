package xm

import (
	"io"
	"testing"

	"github.com/quasilyte/xm/xmfile"
)

// rampingSamples returns a short non-trivial sample so that notes produce
// audible, deterministic PCM bytes.
func rampingSamples() []int16 {
	samples := make([]int16, 64)
	for i := range samples {
		samples[i] = int16((i - 32) * 256)
	}
	return samples
}

// moduleA is a 3-channel module whose playback mutates several runtime
// fields (BPM, tempo, global volume, channel volume/panning).
func moduleA() *xmfile.Module {
	return makeTestModule(testModuleSpec{
		name:        "module-a",
		numChannels: 3,
		bpm:         120,
		tempo:       6,
		linear:      true,
		instruments: []testInstrumentSpec{
			{volume: 64, panning: 128, samples: rampingSamples(), loopType: xmfile.SampleLoopForward},
		},
		rows: [][]testCell{
			{
				{note: 52, instrument: 1, effectType: 0x0F, effectParam: 130},               // set BPM 130
				{note: 53, instrument: 1, volume: 0x30, effectType: 0x08, effectParam: 255}, // set pan
				{note: 54, instrument: 1, effectType: 0x0F, effectParam: 4},                 // set tempo 4
			},
			{
				{note: 52, instrument: 1, effectType: 0x10, effectParam: 30}, // set global volume
				{},
				{},
			},
			{
				{note: 52, instrument: 1},
				{},
				{},
			},
		},
	})
}

// moduleB is a single-channel module with different defaults, used to prove
// that a reload starts from the new module's clean state.
func moduleB() *xmfile.Module {
	return makeTestModule(testModuleSpec{
		name:        "module-b",
		numChannels: 1,
		bpm:         100,
		tempo:       8,
		linear:      true,
		instruments: []testInstrumentSpec{
			{volume: 48, panning: 64, samples: rampingSamples(), loopType: xmfile.SampleLoopNone},
		},
		rows: [][]testCell{
			{{note: 40, instrument: 1}},
			{{note: 41, instrument: 1}},
		},
	})
}

func loadStream(t *testing.T, m *xmfile.Module, cfg LoadModuleConfig) *Stream {
	t.Helper()
	s := NewStream()
	if err := s.LoadModule(m, cfg); err != nil {
		t.Fatalf("LoadModule: %v", err)
	}
	return s
}

// TestLoadModuleCleanState verifies that after a successful LoadModule the
// stream starts from a clean state derived only from the new module/config:
// no BPM, tempo, global volume or per-channel runtime state is inherited.
func TestLoadModuleCleanState(t *testing.T) {
	s := loadStream(t, moduleA(), LoadModuleConfig{})

	// Play enough ticks to exercise the effects and advance every row.
	readFixed(t, s, tickBytes(s)*40)

	if s.bpm != 130 {
		t.Fatalf("precondition BPM = %v, want 130", s.bpm)
	}
	if s.ticksPerRow != 4 {
		t.Fatalf("precondition tempo = %v, want 4", s.ticksPerRow)
	}
	if s.globalVolume == 1.0 {
		t.Fatalf("precondition global volume unchanged")
	}
	if len(s.channels) != 3 {
		t.Fatalf("precondition channels = %d, want 3", len(s.channels))
	}
	ch0 := &s.channels[0]
	if ch0.inst == nil {
		t.Fatalf("precondition: channel 0 has no instrument")
	}
	if ch0.sampleOffset == 0 && ch0.volumeEnvelope.frame == 0 && ch0.rampFrame == 0 {
		t.Fatalf("precondition: channel 0 playback state was never advanced")
	}

	// Reload a different module with explicit BPM/tempo config.
	mb := moduleB()
	if err := s.LoadModule(mb, LoadModuleConfig{BPM: 140, Tempo: 10}); err != nil {
		t.Fatalf("reload module B: %v", err)
	}

	// Stream-level state must come from the new module/config only.
	if s.bpm != 140 {
		t.Errorf("BPM = %v, want 140 (from config), old value leaked", s.bpm)
	}
	if s.ticksPerRow != 10 {
		t.Errorf("tempo = %v, want 10 (from config), old value leaked", s.ticksPerRow)
	}
	if s.module.bpm != 140 || s.module.ticksPerRow != 10 {
		t.Errorf("compiled module defaults not set: bpm=%v tempo=%v", s.module.bpm, s.module.ticksPerRow)
	}
	if s.globalVolume != 1.0 {
		t.Errorf("global volume = %v, want 1.0, old value leaked", s.globalVolume)
	}
	if s.t != 0 || s.bytePos != 0 {
		t.Errorf("playback position not reset: t=%v bytePos=%d", s.t, s.bytePos)
	}
	if s.ended {
		t.Errorf("ended flag should be cleared after LoadModule")
	}
	if len(s.channels) != 1 {
		t.Fatalf("channels = %d, want 1", len(s.channels))
	}
	if len(s.activeChannels) != 0 {
		t.Errorf("active channels = %d, want 0 before playback", len(s.activeChannels))
	}

	// Every channel must be in its pristine initial state.
	for i := range s.channels {
		ch := &s.channels[i]
		if ch.id != i {
			t.Errorf("channel %d id = %d", i, ch.id)
		}
		if ch.inst != nil || ch.note != nil {
			t.Errorf("channel %d retains inst/note", i)
		}
		if ch.volume != 0 || ch.panning != 0 {
			t.Errorf("channel %d retains volume=%v panning=%v", i, ch.volume, ch.panning)
		}
		if ch.sampleOffset != 0 || ch.sampleStep != 0 || ch.period != 0 {
			t.Errorf("channel %d retains sample/period state", i)
		}
		if ch.volumeEnvelope.frame != 0 || ch.panningEnvelope.frame != 0 {
			t.Errorf("channel %d retains envelope frames", i)
		}
		if ch.notePortamentoTargetPeriod != 0 || ch.vibratoStep != 0 || ch.vibratoDepth != 0 {
			t.Errorf("channel %d retains portamento/vibrato state", i)
		}
		if ch.rampFrame != 0 {
			t.Errorf("channel %d retains ramp frame", i)
		}
	}
}

// TestLoadModuleFailureKeepsOldModule ensures that a failed LoadModule leaves
// the previously loaded module fully playable in its original state.
func TestLoadModuleFailureKeepsOldModule(t *testing.T) {
	good := moduleA()

	s := loadStream(t, good, LoadModuleConfig{})
	originalPCM := readFixed(t, s, tickBytes(s)*8)

	// Re-create the good module position and mutate runtime state first.
	s2 := loadStream(t, good, LoadModuleConfig{})
	readFixed(t, s2, tickBytes(s2)*20)
	oldBPM := s2.bpm
	oldGlobal := s2.globalVolume
	oldNumChannels := len(s2.channels)

	// Failure 1: unsupported frequency table (compilation error), same channel count.
	badFlags := moduleA()
	badFlags.Flags = 0
	if err := s2.LoadModule(badFlags, LoadModuleConfig{}); err == nil {
		t.Fatalf("expected LoadModule to fail for Amiga frequency table")
	}

	// Failure 2: compilation error with a *different* channel count. This used
	// to truncate s.channels before the failing compilation.
	badFlagsWide := moduleA()
	badFlagsWide.Flags = 0
	badFlagsWide.NumChannels = 9
	badFlagsWide.Patterns[0].Rows[0].Notes = append(badFlagsWide.Patterns[0].Rows[0].Notes, 0, 0, 0, 0, 0, 0)
	if err := s2.LoadModule(badFlagsWide, LoadModuleConfig{}); err == nil {
		t.Fatalf("expected LoadModule to fail for the wide module")
	}

	// The old module and its runtime-derived state must be intact.
	if len(s2.channels) != oldNumChannels {
		t.Errorf("channels changed after failed load: %d, want %d", len(s2.channels), oldNumChannels)
	}
	if s2.bpm != oldBPM {
		t.Errorf("BPM changed after failed load: %v, want %v", s2.bpm, oldBPM)
	}
	if s2.globalVolume != oldGlobal {
		t.Errorf("global volume changed after failed load: %v, want %v", s2.globalVolume, oldGlobal)
	}

	// The old module must still be playable and produce the same PCM bytes.
	s2.Rewind()
	resumedPCM := readFixed(t, s2, tickBytes(s2)*8)
	if !bytesEqual(originalPCM, resumedPCM) {
		t.Errorf("old module PCM differs after a failed LoadModule")
	}
}

// TestReadEOFStable verifies that after the song end every subsequent Read
// keeps returning io.EOF with zero bytes instead of emitting stale or fresh
// data, regardless of the buffer size used.
func TestReadEOFStable(t *testing.T) {
	s := loadStream(t, moduleB(), LoadModuleConfig{})
	s.SetLooping(false)

	all := readAll(t, s)
	if len(all) == 0 {
		t.Fatalf("expected some PCM before EOF")
	}

	// A read into a buffer smaller than one tick must still report EOF rather
	// than (0, nil); this is the case the original implementation mishandled.
	small := make([]byte, tickBytes(s)/2)
	if n, err := s.Read(small); err != io.EOF || n != 0 {
		t.Fatalf("small post-EOF read: n=%d err=%v, want 0/EOF", n, err)
	}

	buf := make([]byte, tickBytes(s)*2)
	for i := 0; i < 5; i++ {
		n, err := s.Read(buf)
		if err != io.EOF {
			t.Fatalf("post-EOF read #%d err = %v, want io.EOF", i, err)
		}
		if n != 0 {
			t.Fatalf("post-EOF read #%d produced %d stale bytes", i, n)
		}
	}

	// A Rewind must clear the terminal state and allow playback again.
	s.Rewind()
	resumed := readFixed(t, s, tickBytes(s))
	if len(resumed) != tickBytes(s) {
		t.Fatalf("read after Rewind returned %d bytes, want %d", len(resumed), tickBytes(s))
	}
}

// TestLoopingNeverEOF verifies that a looping stream never reports EOF and
// that the natural song-end wrap returns to the same logical start as an
// explicit Rewind, producing identical PCM on every lap.
func TestLoopingNeverEOF(t *testing.T) {
	m := moduleB()
	looping := loadStream(t, m, LoadModuleConfig{})
	looping.SetLooping(true)

	// Reference song length in ticks (rows * tempo), measured independently.
	reference := loadStream(t, m, LoadModuleConfig{})
	songBytes := len(readAll(t, reference))
	if songBytes == 0 {
		t.Fatalf("reference produced no PCM")
	}

	// Read tick-aligned chunks for several song lengths and verify the output
	// is periodic with the song length: byte at position i must equal the byte
	// at position i+songBytes. This proves every natural wrap restarts at the
	// same logical point and that EOF is never returned.
	tb := tickBytes(looping)
	numTicks := (songBytes / tb) * 3
	var recorded []byte
	for i := 0; i < numTicks; i++ {
		chunk := make([]byte, tb+1) // larger than a tick so Read always does work
		n, err := looping.Read(chunk)
		if err != nil {
			t.Fatalf("looping read returned %v, want nil", err)
		}
		recorded = append(recorded, chunk[:n]...)
	}

	if len(recorded) < 2*songBytes {
		t.Fatalf("recorded %d bytes, need at least %d", len(recorded), 2*songBytes)
	}
	for i := 0; i < songBytes; i++ {
		if recorded[i] != recorded[i+songBytes] {
			t.Fatalf("non-periodic output at byte %d: wrap did not restart at the same point", i)
		}
	}
}

// TestLoopAndRewindSameStart verifies that natural song-end looping and an
// explicit Rewind converge on the same logical start, including the emitted
// sync event and the PCM produced right after it.
func TestLoopAndRewindSameStart(t *testing.T) {
	m := moduleB()

	var loopEvents []StreamEvent
	loopStream := loadStream(t, m, LoadModuleConfig{})
	loopStream.SetLooping(true)
	loopStream.SetEventHandler(func(e StreamEvent) {
		loopEvents = append(loopEvents, e)
	})

	var rewindEvents []StreamEvent
	rewindStream := loadStream(t, m, LoadModuleConfig{})
	rewindStream.SetLooping(false)
	rewindStream.SetEventHandler(func(e StreamEvent) {
		rewindEvents = append(rewindEvents, e)
	})

	// Measure one full song independently as the alignment-free reference.
	reference := loadStream(t, m, LoadModuleConfig{})
	referenceSong := readAll(t, reference)
	songBytes := len(referenceSong)
	tb := tickBytes(loopStream)
	numTicks := songBytes / tb

	// Drain the non-looping stream, then exercise both restart paths.
	_ = readAll(t, rewindStream)

	// Natural wrap: read one song (the final read wraps), then a full song.
	_ = readTicks(t, loopStream, numTicks)
	wrappedSong := readTicks(t, loopStream, numTicks)

	// Explicit Rewind on the drained stream, then a full song.
	rewindStream.Rewind()
	rewoundSong := readTicks(t, rewindStream, numTicks)

	// Both restart paths must reproduce the reference song from its start.
	// Compare tick by tick so an internal wrap boundary cannot cause a
	// positional misalignment between the two captured slices.
	for tick := 0; tick < numTicks; tick++ {
		lo, hi := tick*tb, (tick+1)*tb
		if !bytesEqual(wrappedSong[lo:hi], referenceSong[lo:hi]) {
			t.Fatalf("natural wrap tick %d does not match the reference song start", tick)
		}
		if !bytesEqual(rewoundSong[lo:hi], referenceSong[lo:hi]) {
			t.Fatalf("rewind tick %d does not match the reference song start", tick)
		}
	}

	// Both paths must emit exactly one sync event pinned at time 0.
	syncFromLoop := findSyncEvents(loopEvents)
	syncFromRewind := findSyncEvents(rewindEvents)
	if len(syncFromLoop) != 1 {
		t.Fatalf("natural loop wrap emitted %d sync events, want 1", len(syncFromLoop))
	}
	if len(syncFromRewind) != 1 {
		t.Fatalf("explicit rewind emitted %d sync events, want 1", len(syncFromRewind))
	}
	for _, ev := range append(syncFromLoop, syncFromRewind...) {
		if ev.Time != 0 || ev.SyncEventData() != 0 {
			t.Errorf("sync event at time %v (data %v), want time 0 / data 0", ev.Time, ev.SyncEventData())
		}
	}
}

// readTicks collects exactly numTicks tick-aligned chunks from a stream.
func readTicks(t *testing.T, s *Stream, numTicks int) []byte {
	t.Helper()
	tb := tickBytes(s)
	var out []byte
	buf := make([]byte, tb+8)
	for i := 0; i < numTicks; i++ {
		n, err := s.Read(buf)
		if err != nil {
			t.Fatalf("unexpected read error: %v", err)
		}
		out = append(out, buf[:n]...)
	}
	return out
}

// TestRewindSyncEventPosition verifies the sync event time reflects the
// post-rewind position even when invoked mid-playback.
func TestRewindSyncEventPosition(t *testing.T) {
	s := loadStream(t, moduleA(), LoadModuleConfig{})
	var events []StreamEvent
	s.SetEventHandler(func(e StreamEvent) { events = append(events, e) })

	readFixed(t, s, tickBytes(s)*10)
	if s.t == 0 {
		t.Fatalf("precondition: playback time should have advanced")
	}
	s.Rewind()

	syncs := findSyncEvents(events)
	if len(syncs) != 1 {
		t.Fatalf("got %d sync events, want 1", len(syncs))
	}
	if syncs[0].Time != 0 || syncs[0].SyncEventData() != 0 {
		t.Fatalf("rewind sync event time=%v data=%v, want 0/0", syncs[0].Time, syncs[0].SyncEventData())
	}
	if s.t != 0 || s.bytePos != 0 {
		t.Fatalf("rewind did not reset position: t=%v bytePos=%d", s.t, s.bytePos)
	}
}

// TestEncodedXMRoundTrip builds real XM binary, parses it with xmfile and
// plays it, proving the tests work through the genuine parser without any
// external audio files.
func TestEncodedXMRoundTrip(t *testing.T) {
	m := moduleA()
	data := encodeXM(m)
	parsed := parseXM(t, data)

	s := NewStream()
	if err := s.LoadModule(parsed, LoadModuleConfig{}); err != nil {
		t.Fatalf("LoadModule from encoded XM: %v", err)
	}
	pcm := readAll(t, s)
	if len(pcm) == 0 {
		t.Fatalf("encoded XM produced no PCM")
	}

	// A second parse+load into the same stream must reset cleanly.
	parsed2 := parseXM(t, data)
	if err := s.LoadModule(parsed2, LoadModuleConfig{BPM: 150}); err != nil {
		t.Fatalf("reload encoded XM: %v", err)
	}
	if s.bpm != 150 {
		t.Fatalf("BPM = %v, want 150", s.bpm)
	}
}

func findSyncEvents(events []StreamEvent) []StreamEvent {
	var out []StreamEvent
	for _, e := range events {
		if e.Kind == EventSync {
			out = append(out, e)
		}
	}
	return out
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
