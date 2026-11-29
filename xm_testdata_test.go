package xm

import (
	"bytes"
	"encoding/binary"
	"io"

	"github.com/quasilyte/xm/xmfile"
)

// This file contains helpers used by the tests.
//
// All test modules are constructed locally: either directly as
// xmfile.Module values or as encoded XM binary produced by encodeXM.
// No external audio files are needed.

// testCell is a single pattern cell used to build minimal modules.
type testCell struct {
	note        uint8
	instrument  uint8
	volume      uint8
	effectType  uint8
	effectParam uint8
}

func (c testCell) isEmpty() bool {
	return c == testCell{}
}

// testModuleSpec describes a minimal in-memory XM module.
type testModuleSpec struct {
	name        string
	numChannels int
	bpm         int
	tempo       int
	linear      bool
	instruments []testInstrumentSpec
	rows        [][]testCell // rows[channel index within a row]
}

type testInstrumentSpec struct {
	volume   int
	panning  int
	samples  []int16
	loopType xmfile.SampleLoopType
}

// makeTestModule builds an xmfile.Module from a compact in-memory description.
func makeTestModule(spec testModuleSpec) *xmfile.Module {
	flags := uint16(0)
	if spec.linear {
		flags = 1
	}

	m := &xmfile.Module{
		Name:           spec.name,
		TrackerName:    "xm-test",
		Version:        [2]byte{1, 4},
		Flags:          flags,
		NumChannels:    spec.numChannels,
		NumPatterns:    1,
		NumInstruments: len(spec.instruments),
		DefaultBPM:     spec.bpm,
		DefaultTempo:   spec.tempo,
		SongLength:     1,
		PatternOrder:   []uint8{0},
	}

	// The zero note (ID 0) always exists, mirroring the parser behavior.
	m.Notes = []xmfile.PatternNote{{}}

	numRows := len(spec.rows)
	rows := make([]xmfile.PatternRow, numRows)
	for rowIdx, rowCells := range spec.rows {
		noteIDs := make([]uint16, spec.numChannels)
		for chIdx := 0; chIdx < spec.numChannels; chIdx++ {
			var cell testCell
			if chIdx < len(rowCells) {
				cell = rowCells[chIdx]
			}
			if cell.isEmpty() {
				noteIDs[chIdx] = 0
				continue
			}
			id := uint16(len(m.Notes))
			m.Notes = append(m.Notes, xmfile.PatternNote{
				ID:              id,
				Note:            cell.note,
				Instrument:      cell.instrument,
				Volume:          cell.volume,
				EffectType:      cell.effectType,
				EffectParameter: cell.effectParam,
			})
			noteIDs[chIdx] = id
		}
		rows[rowIdx] = xmfile.PatternRow{Notes: noteIDs}
	}
	m.Patterns = []xmfile.Pattern{{Rows: rows}}

	for _, instSpec := range spec.instruments {
		m.Instruments = append(m.Instruments, makeTestInstrument(instSpec))
	}

	return m
}

func makeTestInstrument(spec testInstrumentSpec) xmfile.Instrument {
	inst := xmfile.Instrument{
		Name: "test-inst",
	}
	if len(spec.samples) == 0 {
		return inst
	}

	raw := encodeTestSamples(spec.samples)
	loopStart := 0
	loopLength := 0
	if spec.loopType != xmfile.SampleLoopNone {
		loopLength = len(spec.samples)
	}

	inst.Samples = []xmfile.InstrumentSample{{
		Name:       "test-sample",
		Length:     len(raw),
		LoopStart:  loopStart,
		LoopLength: loopLength,
		Volume:     spec.volume,
		TypeFlags:  uint8(spec.loopType),
		Panning:    uint8(spec.panning),
		Format:     xmfile.SampleFormatDeltaPacked,
		Data:       raw,
	}}
	return inst
}

// encodeTestSamples converts absolute 8-bit-range samples into the
// delta-packed byte representation expected by the compiler.
func encodeTestSamples(samples []int16) []byte {
	data := make([]byte, len(samples))
	prev := int16(0)
	for i, v := range samples {
		delta := int8((v - prev) >> 8)
		data[i] = byte(delta)
		prev += int16(delta) << 8
	}
	return data
}

// ---- Minimal XM binary encoder ----
//
// encodeXM serializes a module produced by makeTestModule into a real XM
// file so that tests can drive the genuine xmfile parser as well.

func encodeXM(m *xmfile.Module) []byte {
	var buf bytes.Buffer
	w := &binaryWriter{w: &buf}

	// Header.
	w.string("Extended Module: ", 17)
	w.string(m.Name, 20)
	w.byte(0x1a)
	w.string(m.TrackerName, 20)
	w.word(uint16(m.Version[0])<<8 | uint16(m.Version[1]))
	// header_size excludes its own 4 bytes (parser subtracts 4): the body is
	// 20 scalar bytes followed by the 256-byte pattern order table = 276.
	w.dword(20 + 256)
	w.word(uint16(m.SongLength))
	w.word(uint16(m.RestartPosition))
	w.word(uint16(m.NumChannels))
	w.word(uint16(m.NumPatterns))
	w.word(uint16(m.NumInstruments))
	w.word(m.Flags)
	w.word(uint16(m.DefaultTempo))
	w.word(uint16(m.DefaultBPM))
	order := make([]byte, 256)
	copy(order, m.PatternOrder)
	w.bytes(order)
	// Patterns.
	for _, pat := range m.Patterns {
		numRows := len(pat.Rows)
		// A fully-specified compact cell is 6 bytes: the marker byte plus
		// the five note fields.
		packedSize := numRows * m.NumChannels * 6
		w.dword(9)
		w.byte(0) // packing type
		w.word(uint16(numRows))
		w.word(uint16(packedSize))
		for _, row := range pat.Rows {
			for _, noteID := range row.Notes {
				n := m.Notes[noteID]
				// Compact form with all five fields present.
				w.byte(0x80 | 0x1f)
				w.byte(n.Note)
				w.byte(n.Instrument)
				w.byte(n.Volume)
				w.byte(n.EffectType)
				w.byte(n.EffectParameter)
			}
		}
	}

	// Instruments.
	for _, inst := range m.Instruments {
		if len(inst.Samples) == 0 {
			// 29-byte instrument header including the 4-byte size field
			// (25 body bytes: name 22 + type 1 + sample count 2).
			w.dword(29)
			w.string(inst.Name, 22)
			w.byte(0) // instrument type
			w.word(0) // number of samples
			continue
		}

		// Standard FT2 instrument header: total 263 bytes including the
		// 4-byte size field, hence a 259-byte body.
		w.dword(263)
		w.string(inst.Name, 22)
		w.byte(0)                         // instrument type
		w.word(uint16(len(inst.Samples))) // number of samples
		// Sample header size field: 40 body bytes plus the 4-byte field.
		w.dword(44)
		w.bytes(make([]byte, 96)) // keymap assignments
		// 12 volume + 12 panning envelope points (24 words total).
		for i := 0; i < 24; i++ {
			w.word(0)
		}
		w.byte(0) // num volume points
		w.byte(0) // num panning points
		w.byte(inst.VolumeSustainPoint)
		w.byte(inst.VolumeLoopStartPoint)
		w.byte(inst.VolumeLoopEndPoint)
		w.byte(inst.PanningSustainPoint)
		w.byte(inst.PanningLoopStartPoint)
		w.byte(inst.PanningLoopEndPoint)
		w.byte(byte(inst.VolumeFlags))
		w.byte(byte(inst.PanningFlags))
		w.byte(inst.VibratoType)
		w.byte(inst.VibratoSweep)
		w.byte(inst.VibratoDepth)
		w.byte(inst.VibratoRate)
		w.word(uint16(inst.VolumeFadeout))
		// The standard 259-byte body contains reserved/trailing bytes beyond
		// the fields we set; pad to keep the parser's end offset aligned.
		if padding := 259 - 189; padding > 0 {
			w.bytes(make([]byte, padding))
		}

		// Sample headers followed by sample data.
		for _, sample := range inst.Samples {
			w.dword(uint32(sample.Length))
			w.dword(uint32(sample.LoopStart))
			w.dword(uint32(sample.LoopLength))
			w.byte(uint8(sample.Volume))
			w.byte(uint8(sample.Finetune))
			w.byte(sample.TypeFlags)
			w.byte(sample.Panning)
			w.byte(uint8(sample.RelativeNote))
			w.byte(0) // delta packed encoding
			w.string(sample.Name, 22)
		}
		for _, sample := range inst.Samples {
			w.bytes(sample.Data)
		}
	}

	return buf.Bytes()
}

type binaryWriter struct {
	w *bytes.Buffer
}

func (b *binaryWriter) byte(v byte)    { b.w.WriteByte(v) }
func (b *binaryWriter) word(v uint16)  { binary.Write(b.w, binary.LittleEndian, v) }
func (b *binaryWriter) dword(v uint32) { binary.Write(b.w, binary.LittleEndian, v) }
func (b *binaryWriter) bytes(v []byte) { b.w.Write(v) }
func (b *binaryWriter) string(s string, l int) {
	pad := make([]byte, l)
	copy(pad, s)
	b.w.Write(pad)
}

// parseXM parses encoded XM bytes through the real xmfile parser.
func parseXM(t testingTB, data []byte) *xmfile.Module {
	t.Helper()
	parser := xmfile.NewParser(xmfile.ParserConfig{})
	m, err := parser.ParseFromBytes(data)
	if err != nil {
		t.Fatalf("parse XM: %v", err)
	}
	return m
}

type testingTB interface {
	Helper()
	Fatalf(format string, args ...any)
}

// ---- playback helpers ----

// tickBytes returns the per-tick byte size of a stream as an int.
func tickBytes(s *Stream) int { return int(s.GetInfo().BytesPerTick) }

// readAll drains the stream until EOF or a safety limit, returning all PCM bytes.
func readAll(t testingTB, s *Stream) []byte {
	t.Helper()
	buf := make([]byte, tickBytes(s)*4)
	var out []byte
	for i := 0; i < 100000; i++ {
		n, err := s.Read(buf)
		out = append(out, buf[:n]...)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("unexpected read error: %v", err)
		}
	}
	t.Fatalf("stream did not reach EOF within the read limit")
	return out
}

// readFixed reads up to size bytes from the stream, stopping at EOF.
// It always hands Read a buffer larger than one tick (Read only emits a tick
// when len(b) > bytesPerTick), so it works even for a one-tick request.
func readFixed(t testingTB, s *Stream, size int) []byte {
	t.Helper()
	out := make([]byte, 0, size)
	chunk := make([]byte, tickBytes(s)*2)
	for len(out) < size {
		n, err := s.Read(chunk)
		out = append(out, chunk[:n]...)
		if err != nil && err != io.EOF {
			t.Fatalf("unexpected read error: %v", err)
		}
		if err == io.EOF || n == 0 {
			break
		}
	}
	if len(out) > size {
		out = out[:size]
	}
	return out
}
