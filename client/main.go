package main

import (
	"context"
	"errors"
	"log"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/lukasmalkmus/stream/bytestream"
	"github.com/lukasmalkmus/stream/client/playback"
)

const (
	remoteAddr   = "localhost:10000"
	resourceName = "song.mp3"
)

func main() {
	// Cancel on Ctrl-C / termination so a pending network Read unblocks
	// immediately instead of blocking until the server closes the stream.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	conn, err := grpc.NewClient(remoteAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		log.Printf("Dial(%q): %v", remoteAddr, err)
		return
	}
	defer conn.Close()

	client := bytestream.NewClient(conn)
	reader, err := client.NewReader(ctx, resourceName)
	if err != nil {
		log.Printf("NewReader(%q): %v", resourceName, err)
		return
	}

	session, err := playback.NewMP3Session(reader)
	if err != nil {
		log.Printf("NewMP3Session(): %v", err)
		return
	}

	switch err := session.Run(ctx); {
	case err == nil:
		log.Printf("playback finished cleanly resource=%q", resourceName)
	case errors.Is(err, context.Canceled):
		log.Printf("playback canceled resource=%q (reader and player closed)", resourceName)
	default:
		log.Printf("playback ended with error resource=%q: %v", resourceName, err)
	}
}
