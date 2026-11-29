package xm

import (
	"testing"

	"github.com/quasilyte/xm/xmfile"
)

func synthModule(numChannels int) *xmfile.Module {
	rows := [][]testCell{}
	row := make([]testCell, numChannels)
	for i := range row {
		row[i] = testCell{note: uint8(40 + i), instrument: 1}
	}
	rows = append(rows, row)
	return makeTestModule(testModuleSpec{
		name:        "synth-mod",
		numChannels: numChannels,
		bpm:         120,
		tempo:       6,
		linear:      true,
		instruments: []testInstrumentSpec{
			{volume: 64, panning: 128, samples: rampingSamples(), loopType: xmfile.SampleLoopForward},
		},
		rows: rows,
	})
}

func loadSynth(t *testing.T, numChannels int) *Synthesizer {
	t.Helper()
	syn := NewSynthesizer(SynthesizerConfig{NumChannels: numChannels})
	if err := syn.LoadInstruments(synthModule(numChannels), LoadModuleConfig{}); err != nil {
		t.Fatalf("LoadInstruments: %v", err)
	}
	return syn
}

func synthPCM(t *testing.T, syn *Synthesizer, note xmfile.PatternNote) []byte {
	t.Helper()
	if err := syn.PlayNote(0.2, note); err != nil {
		t.Fatalf("PlayNote: %v", err)
	}
	// Read several ticks to get past the initial volume ramp and capture
	// a real signal rather than the ramp-up leading zeros.
	size := tickBytes(syn.stream) * 6
	return readFixed(t, syn.stream, size)
}

// TestPlayNoteIndependentState verifies that successive PlayNote calls are
// fully independent: no envelope frame, sample offset, volume, portamento
// target or vibrato phase leaks from one preview into the next.
func TestPlayNoteIndependentState(t *testing.T) {
	syn := loadSynth(t, 2)

	// First preview, with effects that leave behind runtime state.
	first := xmfile.PatternNote{
		Note:            52,
		Instrument:      1,
		EffectType:      0x04, // vibrato
		EffectParameter: 0x32,
	}
	if err := syn.PlayNote(0.3, first); err != nil {
		t.Fatalf("PlayNote #1: %v", err)
	}
	readFixed(t, syn.stream, tickBytes(syn.stream)*4)

	ch := &syn.stream.channels[0]
	if ch.inst == nil || ch.sampleOffset == 0 {
		t.Fatalf("precondition: first note did not advance channel state")
	}
	firstSampleOffset := ch.sampleOffset
	if firstSampleOffset == 0 {
		t.Fatalf("precondition: sample offset was not advanced")
	}

	// A second, different note must start from a pristine channel state.
	second := xmfile.PatternNote{Note: 60, Instrument: 1}
	if err := syn.PlayNote(0.3, second); err != nil {
		t.Fatalf("PlayNote #2: %v", err)
	}

	for i := range syn.stream.channels {
		c := &syn.stream.channels[i]
		if c.volumeEnvelope.frame != 0 || c.panningEnvelope.frame != 0 {
			t.Errorf("channel %d envelope frame leaked: vol=%d pan=%d", i, c.volumeEnvelope.frame, c.panningEnvelope.frame)
		}
		if c.sampleOffset != 0 {
			t.Errorf("channel %d sample offset leaked: %v", i, c.sampleOffset)
		}
		if c.notePortamentoTargetPeriod != 0 || c.notePortamentoValue != 0 {
			t.Errorf("channel %d portamento target leaked", i)
		}
		if c.vibratoStep != 0 || c.vibratoDepth != 0 || c.vibratoPeriodOffset != 0 {
			t.Errorf("channel %d vibrato state leaked: step=%d depth=%v offset=%v",
				i, c.vibratoStep, c.vibratoDepth, c.vibratoPeriodOffset)
		}
		if c.volumeSlideValue != 0 || c.panningSlideValue != 0 || c.globalVolumeSlideValue != 0 {
			t.Errorf("channel %d slide state leaked", i)
		}
		if c.arpeggioRunning || c.arpeggioNoteOffset != 0 {
			t.Errorf("channel %d arpeggio state leaked", i)
		}
		if c.rampFrame != 0 || c.reverse {
			t.Errorf("channel %d ramp/reverse state leaked", i)
		}
	}

	// The stream position must be restarted as well.
	if syn.stream.t != 0 || syn.stream.bytePos != 0 {
		t.Errorf("stream position not reset between notes: t=%v bytePos=%d", syn.stream.t, syn.stream.bytePos)
	}
	if firstSampleOffset == 0 {
		t.Fatalf("first note did not establish distinguishable state")
	}
}

// TestPlayNoteDeterministicAcrossSynths verifies that a note preview on a
// fresh synthesizer matches the second preview on a reused one: evidence that
// the reused synthesizer carries no residue from its previous note.
func TestPlayNoteDeterministicAcrossSynths(t *testing.T) {
	note := xmfile.PatternNote{Note: 55, Instrument: 1}

	fresh := loadSynth(t, 2)
	freshPCM := synthPCM(t, fresh, note)

	reused := loadSynth(t, 2)
	// "Warm up" the reused synthesizer with a different note and effects.
	if err := reused.PlayNote(0.3, xmfile.PatternNote{
		Note:            48,
		Instrument:      1,
		EffectType:      0x03, // note portamento target residue
		EffectParameter: 0x10,
	}); err != nil {
		t.Fatalf("warm-up PlayNote: %v", err)
	}
	readFixed(t, reused.stream, tickBytes(reused.stream)*4)

	reusedPCM := synthPCM(t, reused, note)
	if !bytesEqual(freshPCM, reusedPCM) {
		t.Fatalf("reused synthesizer preview differs from a fresh one")
	}
}

// TestPlayNoteUnusedChannelsSilenced verifies that channels not used by a new
// note do not keep sounding the previous note's sample.
func TestPlayNoteUnusedChannelsSilenced(t *testing.T) {
	syn := loadSynth(t, 2)

	if err := syn.PlayNote(0.2,
		xmfile.PatternNote{Note: 50, Instrument: 1},
		xmfile.PatternNote{Note: 52, Instrument: 1},
	); err != nil {
		t.Fatalf("PlayNote two channels: %v", err)
	}
	readFixed(t, syn.stream, tickBytes(syn.stream)*4)
	if len(syn.stream.activeChannels) == 0 {
		t.Fatalf("precondition: no active channels after two-note preview")
	}

	// Now preview a single note; the second channel must be fully reset.
	if err := syn.PlayNote(0.2, xmfile.PatternNote{Note: 60, Instrument: 1}); err != nil {
		t.Fatalf("PlayNote single channel: %v", err)
	}
	second := &syn.stream.channels[1]
	if second.inst != nil || second.volume != 0 || second.sampleOffset != 0 {
		t.Fatalf("unused channel retained previous note state: inst=%v volume=%v offset=%v",
			second.inst != nil, second.volume, second.sampleOffset)
	}
}

// TestSetInstrumentsRejectMismatch verifies that incompatible instrument sets
// are rejected without disturbing the currently playable state.
func TestSetInstrumentsRejectMismatch(t *testing.T) {
	syn := loadSynth(t, 2)
	note := xmfile.PatternNote{Note: 52, Instrument: 1}
	beforePCM := synthPCM(t, syn, note)
	before := syn.GetInstruments()

	// Re-applying the same compatible set must succeed.
	if err := syn.SetInstruments(before); err != nil {
		t.Fatalf("compatible SetInstruments failed: %v", err)
	}
	afterCompatiblePCM := synthPCM(t, syn, note)
	if !bytesEqual(beforePCM, afterCompatiblePCM) {
		t.Fatalf("PCM changed after compatible SetInstruments")
	}

	// 1. Different channel count.
	other := loadSynth(t, 3).GetInstruments()
	if err := syn.SetInstruments(other); err == nil {
		t.Fatalf("SetInstruments with mismatching channel count must fail")
	}

	// 2. Structurally incompatible module (no synth pattern).
	bad := &SynthesizerInstruments{numChannels: 2}
	bad.instOnly = before.instOnly
	bad.instOnly.patterns = nil
	bad.instOnly.patternOrder = nil
	if err := syn.SetInstruments(bad); err == nil {
		t.Fatalf("SetInstruments with an incompatible module must fail")
	}

	// 3. Nil set.
	if err := syn.SetInstruments(nil); err == nil {
		t.Fatalf("SetInstruments(nil) must fail")
	}

	// The original playable state must be untouched and still sound the same.
	againPCM := synthPCM(t, syn, note)
	if !bytesEqual(beforePCM, againPCM) {
		t.Fatalf("rejected SetInstruments calls altered the playable state")
	}
}

// TestLoadInstrumentsFailureAtomic verifies a failed instrument load leaves
// the previous instrument set and channels intact and playable.
func TestLoadInstrumentsFailureAtomic(t *testing.T) {
	syn := loadSynth(t, 2)
	note := xmfile.PatternNote{Note: 52, Instrument: 1}
	beforePCM := synthPCM(t, syn, note)

	bad := synthModule(2)
	bad.Flags = 0 // Amiga frequency table -> compilation error
	if err := syn.LoadInstruments(bad, LoadModuleConfig{}); err == nil {
		t.Fatalf("expected LoadInstruments to fail")
	}
	if len(syn.stream.channels) != 2 {
		t.Fatalf("channel count changed after failed LoadInstruments: %d", len(syn.stream.channels))
	}

	afterPCM := synthPCM(t, syn, note)
	if !bytesEqual(beforePCM, afterPCM) {
		t.Fatalf("failed LoadInstruments altered the playable state")
	}
}

// TestSynthesizerEncodedRoundTrip drives instruments loaded from real XM
// binary parsed by xmfile, covering the whole local pipeline.
func TestSynthesizerEncodedRoundTrip(t *testing.T) {
	m := synthModule(1)
	parsed := parseXM(t, encodeXM(m))

	syn := NewSynthesizer(SynthesizerConfig{NumChannels: 1})
	if err := syn.LoadInstruments(parsed, LoadModuleConfig{}); err != nil {
		t.Fatalf("LoadInstruments from encoded XM: %v", err)
	}
	pcm := synthPCM(t, syn, xmfile.PatternNote{Note: 52, Instrument: 1})
	if len(pcm) == 0 {
		t.Fatalf("synthesizer produced no PCM")
	}
}
