package main

import (
	"context"
	"mime"
	"net"
	"net/http"
	"time"
)

// Safari refuses HLS served as application/octet-stream, and Go's built-in
// table doesn't know these extensions.
func init() {
	mime.AddExtensionType(".m3u8", "application/vnd.apple.mpegurl")
	mime.AddExtensionType(".m4s", "video/iso.segment")
	mime.AddExtensionType(".mp4", "video/mp4")
	mime.AddExtensionType(".vtt", "text/vtt")
}

// StartServer serves dir behind gate. The advertised entry playlist (the
// master for subtitled casts, the media playlist otherwise) is served from
// gate's frozen, atomically-published bytes: it does not exist as far as HTTP
// is concerned until the helper has verified every playlist it references and
// published it, and afterwards every response is byte-identical. The
// master's subtitle rewrite, synthesized variant line and HDR CODECS /
// VIDEO-RANGE / FRAME-RATE attributes therefore happen once, at publish time,
// rather than being recomputed on each request from files ffmpeg may still be
// writing. Everything else is a plain file serve.
func StartServer(dir string, gate *readiness) (int, func(), error) {
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		return 0, nil, err
	}
	files := http.FileServer(http.Dir(dir))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate.Handler(w, r) {
			return
		}
		// Hide io.ReaderFrom so net/http uses buffered writes for these files.
		// On affected macOS network setups, sendfile can put the body before
		// the HTTP headers. See https://github.com/golang/go/issues/79706.
		files.ServeHTTP(struct{ http.ResponseWriter }{w}, r)
	})
	srv := &http.Server{Handler: handler}
	go srv.Serve(ln)
	shutdown := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}
	return ln.Addr().(*net.TCPAddr).Port, shutdown, nil
}
