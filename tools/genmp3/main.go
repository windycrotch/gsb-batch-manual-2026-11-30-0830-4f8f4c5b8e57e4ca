// Command genmp3 writes a small, valid silent MP3 resource for end-to-end
// playback tests. It emits standard MPEG-1 Layer III frame headers followed by
// zeroed frame bodies, which every MP3 decoder treats as digital silence. The
// result is a genuine MP3 stream (not random bytes), so go-mp3 can decode it
// and the real client can play it.
//
// Usage:
//
//	go run ./tools/genmp3 -o testdata/silence.mp3 -frames 200
package main

import (
	"flag"
	"log"
	"os"
	"path/filepath"
)

func main() {
	out := flag.String("o", "testdata/silence.mp3", "output file path")
	frames := flag.Int("frames", 200, "number of MP3 frames to write")
	flag.Parse()

	// MPEG-1 Layer III, 44.1kHz, 128kbps, joint stereo. Each frame is 417 bytes
	// for this bitrate; frame bodies are zeroed, i.e. silence.
	const (
		frameSize = 417
		// 0xFFFB9004: sync word, MPEG-1, Layer III, no CRC, 128kbps, 44.1kHz,
		// padding=0, joint stereo.
		header0 = 0xFF
		header1 = 0xFB
		header2 = 0x90
		header3 = 0x04
	)

	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		log.Fatalf("MkdirAll(%q): %v", filepath.Dir(*out), err)
	}

	f, err := os.Create(*out)
	if err != nil {
		log.Fatalf("Create(%q): %v", *out, err)
	}
	frame := make([]byte, frameSize)
	frame[0], frame[1], frame[2], frame[3] = header0, header1, header2, header3
	for i := 0; i < *frames; i++ {
		if _, err := f.Write(frame); err != nil {
			_ = f.Close()
			log.Fatalf("Write frame %d: %v", i, err)
		}
	}
	if err := f.Close(); err != nil {
		log.Fatalf("Close: %v", err)
	}
	log.Printf("wrote %d silent MP3 frames (%d bytes) to %q", *frames, *frames*frameSize, *out)
}
