// Copyright 2020 Frederik Zipp. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package canvas

import (
	// Package embed is used to embed the HTML template and JavaScript files.
	_ "embed"
	"fmt"
	"html/template"
	"image/color"
	"log"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var (
	//go:embed web/canvas-websocket.js
	javaScriptCode []byte

	//go:embed web/index.html.tmpl
	indexHTMLCode     string
	indexHTMLTemplate = template.Must(template.New("index.html.tmpl").Parse(indexHTMLCode))
)

// ListenAndServe listens on the TCP network address addr and serves
// an HTML page on "/" with a canvas that connects to the server via
// WebSockets on a "/draw" endpoint. It also serves a JavaScript file on
// "/canvas-websocket.js" that is used by the HTML page to provide this
// functionality.
//
// The run function is called when a client canvas connects to the server.
// The Context parameter of the run function allows the server to send draw
// commands to the canvas and receive events from the canvas. Each instance
// of the run function runs on its own goroutine, so the run function should
// not access shared state without proper synchronization.
//
// The options configure various aspects the canvas such as its size, which
// events to handle etc.
func ListenAndServe(addr string, run func(*Context), opts *Options) error {
	return http.ListenAndServe(addr, NewServeMux(run, opts))
}

// ListenAndServeTLS acts identically to ListenAndServe, except that it
// expects HTTPS / WSS connections. Additionally, files containing a
// certificate and matching private key for the server must be provided. If the
// certificate is signed by a certificate authority, the certFile should be the
// concatenation of the server's certificate, any intermediates, and the CA's
// certificate.
func ListenAndServeTLS(addr, certFile, keyFile string, run func(*Context), opts *Options) error {
	return http.ListenAndServeTLS(addr, certFile, keyFile, NewServeMux(run, opts))
}

// NewServeMux creates a http.ServeMux as used by ListenAndServe.
func NewServeMux(run func(*Context), opts *Options) *http.ServeMux {
	if opts == nil {
		opts = &Options{}
	}
	opts.applyDefaults()
	mux := http.NewServeMux()
	mux.Handle("GET /", &htmlHandler{
		opts: opts,
	})
	mux.HandleFunc("GET /canvas-websocket.js", javaScriptHandler)
	mux.Handle("GET /draw", &drawHandler{
		opts: opts,
		draw: run,
	})
	return mux
}

type htmlHandler struct {
	opts *Options
}

func (h *htmlHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	model := map[string]any{
		"DrawURL":             template.URL("draw"),
		"Width":               h.opts.Width,
		"Height":              h.opts.Height,
		"Title":               h.opts.Title,
		"PageBackground":      template.CSS(rgbaString(h.opts.PageBackground)),
		"EventMask":           h.opts.eventMask(),
		"MouseCursorHidden":   h.opts.MouseCursorHidden,
		"ContextMenuDisabled": h.opts.ContextMenuDisabled,
		"ScaleToPageWidth":    h.opts.ScaleToPageWidth,
		"ScaleToPageHeight":   h.opts.ScaleToPageHeight,
		"ReconnectInterval":   int64(h.opts.ReconnectInterval / time.Millisecond),
	}
	err := indexHTMLTemplate.Execute(w, model)
	if err != nil {
		log.Println(err)
		return
	}
}

func rgbaString(c color.Color) string {
	clr := color.RGBAModel.Convert(c).(color.RGBA)
	return fmt.Sprintf("rgba(%d, %d, %d, %g)", clr.R, clr.G, clr.B, math.Round((float64(clr.A)/255)*100)/100)
}

func javaScriptHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Add("Content-Type", "text/javascript")
	_, err := w.Write(javaScriptCode)
	if err != nil {
		log.Println(err)
		return
	}
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
}

// conn is the part of a *websocket.Conn a session needs. It is an interface
// so that the session lifecycle can be exercised in tests independently of a
// real network connection.
type conn interface {
	ReadMessage() (messageType int, p []byte, err error)
	WriteMessage(messageType int, data []byte) error
	SetWriteDeadline(t time.Time) error
	Close() error
}

// writeTimeout bounds a single frame write. A peer that stops reading (for
// example because the browser was refreshed or the network stalled) must not
// be able to block the session forever: the write fails, the session ends,
// and the draw function is notified with a CloseEvent.
const writeTimeout = 10 * time.Second

type drawHandler struct {
	opts *Options
	draw func(*Context)
}

func (h *drawHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println(err)
		return
	}

	s := newSession(conn, h.draw, h.opts)
	s.serve()
}

// session handles the WebSocket communication of a single client canvas
// connection and the lifetime of its draw function.
//
// The three ways a session can end are: the client disconnects, the client
// reconnects (which is just a disconnect followed by a new session), or the
// draw function returns. In all cases the session is wound down in the same
// order: first the connection is marked as gone, then the draw function is
// notified with a CloseEvent (if it is still running), and only after the
// draw function has actually returned are the channels it may still use
// closed.
type session struct {
	conn conn
	draw func(*Context)
	opts *Options

	// draws carries buffered draw commands from Context.Flush to the writer.
	draws chan []byte
	// events carries decoded client events to the draw function.
	events chan Event
	// done is closed as soon as the session is considered over, either
	// because the WebSocket connection failed or because the draw function
	// returned.
	done     chan struct{}
	doneOnce sync.Once
	// readDone is closed when the event reader has delivered all events it
	// could still read before the connection was lost.
	readDone chan struct{}
	// writeDone is closed when the writer has exited, i.e. after the last
	// frame it accepted has been written to the connection.
	writeDone chan struct{}
	// drawDone is closed when the draw function has returned.
	drawDone chan struct{}
}

func newSession(conn conn, draw func(*Context), opts *Options) *session {
	return &session{
		conn:  conn,
		draw:  draw,
		opts:  opts,
		draws: make(chan []byte),
		// The event channel is buffered so that the reader can go back to
		// ReadMessage while the draw function is busy drawing a frame. If the
		// reader were blocked handing over an event, a disconnect that happens
		// in that moment would not be noticed until the draw function got
		// around to reading events again. FIFO order is preserved.
		events:    make(chan Event, 64),
		done:      make(chan struct{}),
		readDone:  make(chan struct{}),
		writeDone: make(chan struct{}),
		drawDone:  make(chan struct{}),
	}
}

func (s *session) closeDone() {
	s.doneOnce.Do(func() { close(s.done) })
}

func (s *session) serve() {
	ctx := newSessionContext(s.draws, s.events, s.done, s.opts)

	var wg sync.WaitGroup
	wg.Add(4)
	go s.readMessages(&wg)
	go s.writeMessages(&wg)
	go s.runDraw(ctx, &wg)
	go s.notifyClose(&wg)

	// Unblock any pending read once the session is over and the writer has
	// finished: a read blocked in ReadMessage would otherwise keep the
	// session alive after the draw function returned. Closing only after the
	// writer is done makes sure the last frame flushed by the draw function
	// is still delivered instead of being cut off by the close.
	go func() {
		<-s.done
		<-s.writeDone
		s.conn.Close()
	}()

	wg.Wait()

	// The draw function has returned, so nothing can legitimately use the
	// event channel anymore: only now is it closed, which releases the
	// session's resources. The draws channel is deliberately left open: it
	// has no consumer left, and closing it could turn a late Flush from a
	// leaked goroutine into a send on a closed channel panic. Flush itself
	// stops delivering as soon as the session's done channel is closed.
	s.conn.Close()
	close(s.events)
}

// runDraw calls the draw function of the session and marks the session as
// over when it returns. A draw function returning on its own terminates the
// connection, just like a client disconnect does.
func (s *session) runDraw(ctx *Context, wg *sync.WaitGroup) {
	defer wg.Done()
	defer func() {
		close(s.drawDone)
		s.closeDone()
	}()
	s.draw(ctx)
}

// notifyClose delivers a CloseEvent to the draw function once the session is
// over, unless the draw function has already returned by itself. It stops
// waiting as soon as the draw function is gone, so a draw function that does
// not read events cannot keep the session from ending after it returned.
//
// Events that the reader already decoded before the connection was lost are
// delivered before the CloseEvent, so the draw function observes them in the
// order they arrived.
func (s *session) notifyClose(wg *sync.WaitGroup) {
	defer wg.Done()
	select {
	case <-s.drawDone:
		return
	case <-s.done:
	}
	// Wait until the reader cannot produce any further events, so that the
	// CloseEvent is guaranteed to be the last event the draw function sees.
	select {
	case <-s.readDone:
	case <-s.drawDone:
		return
	}
	select {
	case s.events <- CloseEvent{}:
	case <-s.drawDone:
	}
}

func (s *session) writeMessages(wg *sync.WaitGroup) {
	defer wg.Done()
	defer close(s.writeDone)
	for {
		// Once the session is over, stop without accepting another frame, so
		// the session can finish even if some goroutine keeps flushing.
		select {
		case <-s.done:
			return
		default:
		}
		select {
		case message := <-s.draws:
			// The deadline keeps a stalled peer from blocking the writer (and
			// with it the whole session) indefinitely.
			if err := s.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
				s.closeDone()
				return
			}
			err := s.conn.WriteMessage(websocket.BinaryMessage, message)
			if err != nil {
				s.closeDone()
				return
			}
		case <-s.done:
			return
		}
	}
}

func (s *session) readMessages(wg *sync.WaitGroup) {
	defer wg.Done()
	// Declared after wg.Done so that it runs before it: closing done is what
	// unblocks the other goroutines. readDone is closed afterwards (defer
	// order is LIFO), i.e. once no more events can arrive.
	defer close(s.readDone)
	defer s.closeDone()
	for {
		messageType, p, err := s.conn.ReadMessage()
		if err != nil {
			return
		}
		if messageType != websocket.BinaryMessage {
			continue
		}
		event, err := decodeEvent(p)
		if err != nil {
			continue
		}
		// An event that was already decoded is still handed to the draw
		// function even if the connection was lost in the meantime, so the
		// draw function sees the events in the order they arrived, followed
		// by the CloseEvent. Only a draw function that has returned (and will
		// never read again) releases the reader early.
		select {
		case s.events <- event:
		case <-s.drawDone:
			return
		}
	}
}
