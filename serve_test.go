// Copyright 2022 Frederik Zipp. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package canvas

import (
	"errors"
	"image"
	"image/color"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRGBAString(t *testing.T) {
	tests := []struct {
		name  string
		color color.Color
		want  string
	}{
		{"zero", color.RGBA{}, "rgba(0, 0, 0, 0)"},
		{"black", color.Black, "rgba(0, 0, 0, 1)"},
		{"white", color.White, "rgba(255, 255, 255, 1)"},
		{"red", color.RGBA{R: 0xFF, A: 0xFF}, "rgba(255, 0, 0, 1)"},
		{"green", color.RGBA{G: 0xFF, A: 0xFF}, "rgba(0, 255, 0, 1)"},
		{"blue", color.RGBA{B: 0xFF, A: 0xFF}, "rgba(0, 0, 255, 1)"},
		{"grey", color.RGBA{R: 0x7F, G: 0x7F, B: 0x7F, A: 0xFF}, "rgba(127, 127, 127, 1)"},
		{"grey semi-transparent", color.RGBA{R: 0x7F, G: 0x7F, B: 0x7F, A: 0x7F}, "rgba(127, 127, 127, 0.5)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rgbaString(tt.color)
			if got != tt.want {
				t.Errorf("rgbaString(%v) = %v, want: %v", tt.color, got, tt.want)
			}
		})
	}
}

// fakeConn is an in-memory conn for exercising the session lifecycle. Tests
// feed incoming messages with sendRead, inspect outgoing draw messages on
// writes, and simulate a client disconnect with disconnect or Close.
type fakeConn struct {
	reads  chan readResult
	writes chan []byte
	closed chan struct{}

	closeOnce sync.Once
}

type readResult struct {
	messageType int
	p           []byte
	err         error
}

func newFakeConn() *fakeConn {
	return &fakeConn{
		reads:  make(chan readResult, 16),
		writes: make(chan []byte, 1024),
		closed: make(chan struct{}),
	}
}

// sendRead queues an incoming WebSocket message.
func (c *fakeConn) sendRead(messageType int, p []byte) {
	c.reads <- readResult{messageType: messageType, p: p}
}

// disconnect makes the next or currently blocked read fail, as a client
// disconnect would.
func (c *fakeConn) disconnect() {
	c.reads <- readResult{err: errors.New("fake conn: disconnected")}
}

func (c *fakeConn) ReadMessage() (int, []byte, error) {
	select {
	case r := <-c.reads:
		return r.messageType, r.p, r.err
	case <-c.closed:
		return 0, nil, errors.New("fake conn: closed")
	}
}

func (c *fakeConn) WriteMessage(_ int, data []byte) error {
	select {
	case <-c.closed:
		return errors.New("fake conn: closed")
	default:
	}
	cp := append([]byte(nil), data...)
	select {
	case c.writes <- cp:
		return nil
	case <-c.closed:
		return errors.New("fake conn: closed")
	}
}

func (c *fakeConn) SetWriteDeadline(time.Time) error { return nil }

func (c *fakeConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *fakeConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

func startSession(c conn, draw func(*Context), opts *Options) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		newSession(c, draw, opts).serve()
	}()
	return done
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not finish in time")
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func mouseMoveMessage(x, y uint32) []byte {
	return []byte{
		0x01,                                                // Event type: MouseMoveEvent
		0x00,                                                // Buttons
		byte(x >> 24), byte(x >> 16), byte(x >> 8), byte(x), // X
		byte(y >> 24), byte(y >> 16), byte(y >> 8), byte(y), // Y
		0x00, // Modifier keys
	}
}

// TestSessionSurvivesDrawingAfterDisconnect verifies that a draw function
// which keeps drawing and flushing after the client connection is gone
// neither panics nor blocks. The draw function is notified via a CloseEvent
// and quits on its own; only then does the session finish.
func TestSessionSurvivesDrawingAfterDisconnect(t *testing.T) {
	c := newFakeConn()
	firstFlushed := make(chan struct{})
	closeReceived := make(chan struct{})
	drawReturned := make(chan struct{})

	draw := func(ctx *Context) {
		defer close(drawReturned)
		// Normal path: one frame flushed while the connection is alive.
		ctx.SetFillStyle(color.White)
		ctx.Flush()
		close(firstFlushed)

		// Wait for the CloseEvent. Any other event must be delivered first.
		var events []Event
		for {
			ev := <-ctx.Events()
			events = append(events, ev)
			if _, ok := ev.(CloseEvent); ok {
				break
			}
		}
		if len(events) != 2 {
			t.Errorf("got %d events before CloseEvent, want 1", len(events)-1)
		}
		if _, ok := events[0].(MouseMoveEvent); !ok {
			t.Errorf("first event = %T, want MouseMoveEvent", events[0])
		}
		if _, ok := events[len(events)-1].(CloseEvent); !ok {
			t.Errorf("last event = %T, want CloseEvent", events[len(events)-1])
		}
		close(closeReceived)

		// The connection is gone. All of this must be a no-op, not a panic.
		for i := 0; i < 100; i++ {
			img := ctx.CreateImageData(image.NewRGBA(image.Rect(0, 0, 8, 8)))
			g := ctx.CreateLinearGradient(0, 0, 1, 1)
			g.AddColorStop(0, color.Black)
			p := ctx.CreatePattern(img, PatternRepeat)
			ctx.SetFillStyleGradient(g)
			ctx.SetFillStylePattern(p)
			ctx.DrawImage(img, 0, 0)
			p.Release()
			g.Release()
			img.Release()
			ctx.Flush()
		}
	}

	done := startSession(c, draw, nil)
	waitSignal(t, firstFlushed, "first flush")

	// The normal-path frame is written to the connection.
	select {
	case got := <-c.writes:
		want := []byte{byte(bFillStyle), 0xFF, 0xFF, 0xFF, 0xFF}
		if string(got) != string(want) {
			t.Errorf("first message = % x, want % x", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first flush was not written to the connection")
	}

	c.sendRead(websocket.BinaryMessage, mouseMoveMessage(10, 20))
	c.disconnect()

	waitSignal(t, closeReceived, "CloseEvent")
	waitSignal(t, drawReturned, "draw function return")
	waitDone(t, done)
}

// TestSessionResourceIDsDontOverlapAfterReconnect verifies that a new session
// never hands out resource IDs that a previous session may already have used.
func TestSessionResourceIDsDontOverlapAfterReconnect(t *testing.T) {
	type ids struct {
		imageData []uint32
		gradient  []uint32
		pattern   []uint32
	}
	run := func() ids {
		c := newFakeConn()
		result := make(chan ids, 1)
		draw := func(ctx *Context) {
			var got ids
			for i := 0; i < 3; i++ {
				img := ctx.CreateImageData(image.NewRGBA(image.Rect(0, 0, 1, 1)))
				got.imageData = append(got.imageData, img.id)
			}
			for i := 0; i < 2; i++ {
				got.gradient = append(got.gradient, ctx.CreateLinearGradient(0, 0, 0, 0).id)
			}
			got.pattern = append(got.pattern, ctx.CreatePattern(&ImageData{id: 0}, PatternRepeat).id)
			ctx.Flush()
			result <- got
		}
		waitDone(t, startSession(c, draw, nil))
		return <-result
	}

	first := run()
	second := run()

	for _, kind := range []struct {
		name string
		a, b []uint32
	}{
		{"ImageData", first.imageData, second.imageData},
		{"Gradient", first.gradient, second.gradient},
		{"Pattern", first.pattern, second.pattern},
	} {
		seen := make(map[uint32]bool)
		for _, id := range kind.a {
			seen[id] = true
		}
		for _, id := range kind.b {
			if seen[id] {
				t.Errorf("%s ID %d was reused by a new session", kind.name, id)
			}
		}
	}
}

// TestSessionClosesConnectionWhenDrawReturns verifies that a draw function
// returning on its own terminates the session and closes the connection.
func TestSessionClosesConnectionWhenDrawReturns(t *testing.T) {
	c := newFakeConn()
	drawReturned := make(chan struct{})
	draw := func(ctx *Context) {
		defer close(drawReturned)
		ctx.BeginPath()
		ctx.Flush()
	}

	done := startSession(c, draw, nil)
	waitSignal(t, drawReturned, "draw function return")
	waitDone(t, done)

	if !c.isClosed() {
		t.Error("connection was not closed after the draw function returned")
	}
}

// TestSessionEventOrder verifies that events reach the draw function in the
// order they arrived, followed by the CloseEvent.
func TestSessionEventOrder(t *testing.T) {
	c := newFakeConn()
	received := make(chan []Event, 1)
	draw := func(ctx *Context) {
		var events []Event
		for {
			ev := <-ctx.Events()
			events = append(events, ev)
			if _, ok := ev.(CloseEvent); ok {
				received <- events
				return
			}
		}
	}

	done := startSession(c, draw, nil)
	c.sendRead(websocket.BinaryMessage, mouseMoveMessage(1, 2))
	c.sendRead(websocket.BinaryMessage, mouseMoveMessage(3, 4))
	c.sendRead(websocket.TextMessage, []byte("ignored, not binary"))
	c.sendRead(websocket.BinaryMessage, []byte{0xFA}) // unknown event type
	c.sendRead(websocket.BinaryMessage, mouseMoveMessage(5, 6))
	c.disconnect()

	waitDone(t, done)

	got := <-received
	want := []Event{
		MouseMoveEvent{MouseEvent{X: 1, Y: 2}},
		MouseMoveEvent{MouseEvent{X: 3, Y: 4}},
		MouseMoveEvent{MouseEvent{X: 5, Y: 6}},
		CloseEvent{},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d events, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d = %#v, want %#v", i, got[i], want[i])
		}
	}
}

// TestSessionDrawReturnsWithPendingEvents verifies that a draw function that
// returns without reading its events cannot deadlock the session: the pending
// events are simply dropped.
func TestSessionDrawReturnsWithPendingEvents(t *testing.T) {
	c := newFakeConn()
	drawReturned := make(chan struct{})
	draw := func(ctx *Context) {
		defer close(drawReturned)
		// No event is read at all.
		ctx.FillRect(0, 0, 1, 1)
		ctx.Flush()
	}

	done := startSession(c, draw, nil)
	for i := 0; i < 8; i++ {
		c.sendRead(websocket.BinaryMessage, mouseMoveMessage(uint32(i), uint32(i)))
	}
	waitSignal(t, drawReturned, "draw function return")
	waitDone(t, done)
}

// TestSessionClosesChannelsOnlyAfterDrawReturned verifies that the event
// channel is not closed while the draw function is still using it: the draw
// function keeps receiving after the disconnect until its CloseEvent.
func TestSessionClosesChannelsOnlyAfterDrawReturned(t *testing.T) {
	c := newFakeConn()
	drawStarted := make(chan struct{})
	continueDrawing := make(chan struct{})
	drawReturned := make(chan struct{})

	draw := func(ctx *Context) {
		defer close(drawReturned)
		close(drawStarted)
		<-continueDrawing
		// Flushing and drawing while the connection is already gone must not
		// panic due to a prematurely closed channel.
		for i := 0; i < 10; i++ {
			ctx.FillRect(0, 0, 1, 1)
			ctx.Flush()
		}
		<-ctx.Events() // CloseEvent
	}

	done := startSession(c, draw, nil)
	waitSignal(t, drawStarted, "draw function start")
	c.disconnect()
	close(continueDrawing)

	waitSignal(t, drawReturned, "draw function return")
	waitDone(t, done)
}

// TestSessionOverRealWebSocket exercises the full stack: an actual WebSocket
// connection, multiple flushed frames, an event from the client, and a client
// disconnect while the draw function is still drawing.
func TestSessionOverRealWebSocket(t *testing.T) {
	firstFrame := make(chan struct{}, 1)
	closeReceived := make(chan struct{})
	drawReturned := make(chan struct{})

	draw := func(ctx *Context) {
		defer close(drawReturned)
		ctx.BeginPath()
		ctx.Flush()
		firstFrame <- struct{}{} // signal: first frame flushed

		for {
			ev := <-ctx.Events()
			if _, ok := ev.(CloseEvent); ok {
				close(closeReceived)
				break
			}
		}
		// Keep drawing after the disconnect; must not panic.
		for i := 0; i < 5; i++ {
			ctx.FillRect(0, 0, 1, 1)
			ctx.Flush()
		}
	}

	mux := NewServeMux(draw, nil)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/draw"
	ws, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	waitSignal(t, firstFrame, "first frame")

	// Read the first frame: multiple flushes must arrive in order.
	if err := ws.WriteMessage(websocket.BinaryMessage, mouseMoveMessage(7, 8)); err != nil {
		t.Fatalf("write event: %v", err)
	}
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("read first frame: %v", err)
	}
	if len(msg) != 1 || msg[0] != byte(bBeginPath) {
		t.Errorf("first frame = % x, want [%02x]", msg, bBeginPath)
	}

	// Abrupt client disconnect while the draw function waits for events.
	ws.Close()

	waitSignal(t, closeReceived, "CloseEvent")
	waitSignal(t, drawReturned, "draw function return")
}

// TestSessionFrameOrder verifies that on a normal, healthy connection
// consecutive Flush calls deliver complete frames in exactly the order and
// with exactly the content they were drawn with.
func TestSessionFrameOrder(t *testing.T) {
	framesDrawn := make(chan struct{})
	draw := func(ctx *Context) {
		ctx.SetFillStyle(color.RGBA{R: 1, G: 2, B: 3, A: 4})
		ctx.Flush()
		ctx.BeginPath()
		ctx.MoveTo(1, 2)
		ctx.LineTo(3, 4)
		ctx.Flush()
		ctx.FillRect(5, 6, 7, 8)
		ctx.Flush()
		close(framesDrawn)
		<-ctx.Events() // CloseEvent
	}

	mux := NewServeMux(draw, nil)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/draw"
	ws, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))

	var got [][]byte
	for i := 0; i < 3; i++ {
		_, msg, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read frame %d: %v", i, err)
		}
		got = append(got, msg)
	}

	want := [][]byte{
		{byte(bFillStyle), 1, 2, 3, 4},
		{
			byte(bBeginPath),
			byte(bMoveTo), 0x3f, 0xf0, 0, 0, 0, 0, 0, 0, 0x40, 0, 0, 0, 0, 0, 0, 0,
			byte(bLineTo), 0x40, 0x08, 0, 0, 0, 0, 0, 0, 0x40, 0x10, 0, 0, 0, 0, 0, 0,
		},
		{
			byte(bFillRect),
			0x40, 0x14, 0, 0, 0, 0, 0, 0,
			0x40, 0x18, 0, 0, 0, 0, 0, 0,
			0x40, 0x1c, 0, 0, 0, 0, 0, 0,
			0x40, 0x20, 0, 0, 0, 0, 0, 0,
		},
	}
	for i := range want {
		if len(got[i]) != len(want[i]) {
			t.Errorf("frame %d length = %d, want %d: % x", i, len(got[i]), len(want[i]), got[i])
			continue
		}
		for j := range want[i] {
			if got[i][j] != want[i][j] {
				t.Errorf("frame %d = % x, want % x", i, got[i], want[i])
				break
			}
		}
	}

	waitSignal(t, framesDrawn, "frames drawn")
	ws.Close()
}

// TestSessionReconnectIDsOverRealWebSocket verifies over an actual WebSocket
// that the draw commands of a reconnected client carry resource IDs that do
// not collide with those of the previous connection.
func TestSessionReconnectIDsOverRealWebSocket(t *testing.T) {
	ids := make(chan uint32, 2)
	draw := func(ctx *Context) {
		g := ctx.CreateLinearGradient(0, 0, 0, 0)
		ctx.Flush()
		ids <- g.id
		<-ctx.Events() // CloseEvent
	}

	mux := NewServeMux(draw, nil)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/draw"

	readID := func() uint32 {
		ws, _, err := websocket.DefaultDialer.Dial(url, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer ws.Close()
		ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, msg, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if len(msg) < 5 || msg[0] != byte(bCreateLinearGradient) {
			t.Fatalf("unexpected frame: % x", msg)
		}
		return uint32(msg[1])<<24 | uint32(msg[2])<<16 | uint32(msg[3])<<8 | uint32(msg[4])
	}

	first := readID()
	second := readID()
	if first == second {
		t.Errorf("reconnected session reused gradient ID %d", first)
	}
	if got := <-ids; got != first {
		t.Errorf("draw function reported ID %d, frame carried %d", got, first)
	}
	<-ids
}
