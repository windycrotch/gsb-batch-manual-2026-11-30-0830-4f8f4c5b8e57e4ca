# lukasmalkmus/stream

> A robust MP3 streaming example over gRPC with explicit lifecycle handling.

This project streams an MP3 (or any byte resource) over gRPC and plays it as it
arrives, using Go's `io.Reader`/`io.Writer` interfaces. The focus of this
version is **observable, reliable session teardown** across the three ways a
session can end: normal completion, mid-stream cancellation and failure.

## Layout

| Path                       | Responsibility                                                            |
| -------------------------- | ------------------------------------------------------------------------- |
| `proto/`                   | the `ByteStream` service definition and generated code                    |
| `bytestream/`              | client-side `io.Reader` over the gRPC stream                              |
| `server/streamserver/`     | testable `ByteStreamServer` implementation with stats and lifecycle codes |
| `client/playback/`         | `Session` that owns decoder, reader and player lifecycle                  |
| `server/main.go`           | wires the server onto a TCP listener                                      |
| `client/main.go`           | wires a play session and cancels it on SIGINT/SIGTERM                     |
| `tools/genresource`        | writes a deterministic byte resource                                      |
| `tools/genmp3`             | writes a valid silent MP3 resource                                        |
| `tools/smokeclient`        | device-free client for manual lifecycle checks                            |
| `e2e/`                     | acceptance tests over a real loopback gRPC connection                     |

## Client lifecycle (`bytestream.Reader`)

`Read` terminates in exactly one well-defined way:

- **Clean stream end** → `io.EOF`.
- **Server error / connection drop** → the gRPC error; every later `Read`
  returns the same sticky error.
- **Empty response budget exhausted** → `bytestream.ErrEmptyResponseLimitExceeded`.
  An empty `ReadResponse` keeps the stream alive but carries no data; it is
  never treated as EOF. The reader retries with the existing jittered backoff
  (base 10ms, cap 1s) for at most `maxTries` (5) consecutive empties, then
  fails with an identifiable error instead of waiting forever.
- **Context canceled while in `Recv` or backoff** → the context error
  (`context.Canceled`/`context.DeadlineExceeded`) returns promptly. A blocked
  `Recv` is raced against the context so it never has to wait for the next
  wire message.
- **Reader closed** → `io.ErrClosedPipe`.

`Close` cancels the underlying RPC (which unblocks a pending `Read`) and calls
`CloseSend`. It is idempotent and safe to call concurrently; repeated calls are
no-ops that never double-release.

`client/playback.Session` owns the decoder, reader and audio player. `Run`
plays until EOF, error or context cancellation, and always closes the player
and reader exactly once (`sync.Once`). Cancellation is reported as the context
error, never masked by the downstream "closed pipe" error.

## Server lifecycle (`streamserver.Server`)

Each `Read` RPC returns a distinct, observable status:

| Condition                              | gRPC code           |
| -------------------------------------- | ------------------- |
| Empty `resource_name`                  | `InvalidArgument`   |
| Resource does not exist                | `NotFound`          |
| Resource exists but cannot be opened   | `Internal`          |
| Read error while streaming             | `Internal`          |
| `Send` failure (transport)             | `Unavailable`       |
| Client left before completion          | `Canceled`          |
| Full resource streamed                 | `OK`                |

- The client context is checked on every loop iteration and after a failed
  send, so when a client leaves the server **stops reading immediately** and
  closes the file handle via a `sync.Once`-guarded release — it never drains
  the rest of the file into a dead stream.
- Every RPC opens its own independent handle, so concurrent reads of the same
  resource never share state.
- `Server.Stats()` exposes counters (`Completed`, `Canceled`, `SendFailed`,
  `ReadFailed`, `NotFound`, `OpenFailed`, `InvalidArgs`, current and peak open
  handles) for asserting outcomes in tests.

## Acceptance tests

`go test ./...` runs unit tests plus the `e2e` package, which exercises all six
required scenarios over a **real gRPC TCP connection** (HTTP/2 on loopback, no
mocked transport):

1. Normal playback runs to completion (`OK`, EOF, zero handles left).
2. Mid-stream cancellation (`context.Canceled` client-side, `Canceled`
   server-side, reading stops, handle released).
3. Server-side read error (`Internal`, handle released).
4. Empty-response retry exhaustion (`ErrEmptyResponseLimitExceeded`, bounded).
5. Concurrent reads of one resource (all complete correctly, independent
   handles all released).
6. Repeated `Close` (no error, no double-release, later reads fail closed).

Run them with the race detector:

```sh
go test ./... -race
```

## Manual smoke test

```sh
# terminal 1
go run ./tools/genmp3 -o song.mp3 -frames 400
go run ./server

# terminal 2
go run ./tools/smokeclient -resource song.mp3 -mode full     # clean EOF
go run ./tools/smokeclient -resource song.mp3 -mode cancel   # mid-stream cancel
go run ./tools/smokeclient -resource song.mp3 -mode close    # idempotent Close

# real audio player (needs an audio device)
go run ./client
```

## Background

Package `bytestream` is a trimmed version of
https://godoc.org/google.golang.org/api/transport/bytestream (reader only), and
`bytestream.proto` is a trimmed version of the Google ByteStream API.
