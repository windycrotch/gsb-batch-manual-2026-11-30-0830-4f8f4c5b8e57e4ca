package main

import (
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"

	pb "github.com/lukasmalkmus/stream/proto"
	"github.com/lukasmalkmus/stream/server/streamserver"
)

func main() {
	lis, err := net.Listen("tcp", ":10000")
	if err != nil {
		log.Printf("Listen(): %v", err)
		return
	}

	g := grpc.NewServer()
	pb.RegisterByteStreamServer(g, streamserver.New())

	// Graceful shutdown on signal: in-flight streams finish their current
	// operation and observe their context ending, which releases their
	// resource handles.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		log.Printf("received %v, shutting down", sig)
		g.GracefulStop()
	}()

	log.Println("Serving on", lis.Addr().String())
	if err := g.Serve(lis); err != nil {
		log.Fatalln(err)
	}
}
