// Command smokeclient is a device-free client for manually verifying the
// streaming lifecycle over a real gRPC connection. It reads a resource through
// bytestream.Reader and reports the observable outcome.
//
// Modes:
//
//	full     read the whole resource and report bytes + clean EOF (default)
//	cancel   cancel the context after a few chunks and report the cancel error
//	close    close the reader repeatedly and report any (non-)errors
//
// Usage:
//
//	go run ./tools/smokeclient -addr localhost:10000 -resource song.mp3 -mode full
package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/lukasmalkmus/stream/bytestream"
)

func main() {
	addr := flag.String("addr", "localhost:10000", "server address")
	resource := flag.String("resource", "song.mp3", "resource name")
	mode := flag.String("mode", "full", "full|cancel|close")
	flag.Parse()

	conn, err := grpc.NewClient(*addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		log.Fatalf("NewClient: %v", err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reader, err := bytestream.NewClient(conn).NewReader(ctx, *resource)
	if err != nil {
		log.Fatalf("NewReader: %v", err)
	}

	switch *mode {
	case "full":
		n, err := io.Copy(io.Discard, reader)
		if err != nil {
			log.Fatalf("stream ended with error after %d bytes: %v", n, err)
		}
		_, err = reader.Read(make([]byte, 4))
		log.Printf("full mode OK: %d bytes, terminal err = %v (want EOF=%v)", n, err, errors.Is(err, io.EOF))

	case "cancel":
		buf := make([]byte, 1024)
		total := 0
		for i := 0; i < 3; i++ {
			n, err := reader.Read(buf)
			total += n
			if err != nil {
				log.Fatalf("unexpected early error: %v", err)
			}
		}
		cancel()
		start := time.Now()
		_, err := io.Copy(io.Discard, reader)
		log.Printf("cancel mode: %d bytes before cancel, unblocked in %v, err = %v (want canceled=%v)",
			total, time.Since(start), err, errors.Is(err, context.Canceled))

	case "close":
		for i := 0; i < 4; i++ {
			if err := reader.Close(); err != nil {
				log.Fatalf("Close #%d returned error: %v", i, err)
			}
		}
		_, err := reader.Read(make([]byte, 4))
		log.Printf("close mode OK: repeated Close error-free, Read after Close = %v (want closedpipe=%v)",
			err, errors.Is(err, io.ErrClosedPipe))

	default:
		log.Fatalf("unknown mode %q", *mode)
	}
}
