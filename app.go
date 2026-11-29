package main

import (
	"context"
)

// App struct
type App struct {
	ctx context.Context
}

// NewApp creates a new App application struct
func NewApp() *App {
	return &App{}
}

// startup is called when the app starts. The context is saved
// so we can call the runtime methods
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// Play opens a new playback session for the given RTSP URL. It always returns
// a JSON-encoded PlayResult: failures carry an explicit error message and are
// never represented by an empty string.
func (a *App) Play(uuid string, data string) string {
	return encodeResult(Play(uuid, data))
}

// Stop closes the playback session created by Play. Releasing the session
// frees its client slot so it is no longer counted as an online viewer; when
// the stream has no viewers left its on-demand puller exits on its own.
func (a *App) Stop(sessionID string) string {
	return encodeResult(Stop(sessionID))
}
