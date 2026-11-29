// Command genresource creates a small local resource used for the streaming
// acceptance tests. It writes deterministic pseudo-random bytes so repeated
// runs reproduce byte-identical files; the bytes need not be a valid MP3 since
// the acceptance pipeline uses an identity decoder instead of a real audio
// stack. For an end-to-end demo with the real client, point the client's
// resourceName at any MP3 file instead.
//
// Usage:
//
//	go run ./tools/genresource -o testdata/song.mp3 -size 262144
package main

import (
	"flag"
	"log"
	"math/rand"
	"os"
	"path/filepath"
)

func main() {
	out := flag.String("o", "testdata/song.mp3", "output file path")
	size := flag.Int("size", 256*1024, "resource size in bytes")
	seed := flag.Int64("seed", 1, "deterministic random seed")
	flag.Parse()

	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		log.Fatalf("MkdirAll(%q): %v", filepath.Dir(*out), err)
	}

	data := make([]byte, *size)
	rng := rand.New(rand.NewSource(*seed))
	if _, err := rng.Read(data); err != nil {
		log.Fatalf("generating data: %v", err)
	}
	if err := os.WriteFile(*out, data, 0o644); err != nil {
		log.Fatalf("WriteFile(%q): %v", *out, err)
	}
	log.Printf("wrote %d bytes to %q", *size, *out)
}
