package youtube

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	musicpb "github.com/kumneger0/yt-tracks/gen"
	"github.com/kumneger0/yt-tracks/internal/config"
	"github.com/kumneger0/yt-tracks/internal/types"
)

func TestStreamAndDuration_IsFresh(t *testing.T) {
	const testAudioURL = "http://example.com/audio"

	tests := []struct {
		name     string
		input    *types.StreamAndDuration
		maxAge   time.Duration
		expected bool
	}{
		{
			name:     "nil object",
			input:    nil,
			maxAge:   StreamURLMaxAge,
			expected: false,
		},
		{
			name: "empty URL",
			input: &types.StreamAndDuration{
				URL:       "",
				Duration:  "120",
				FetchedAt: time.Now(),
			},
			maxAge:   StreamURLMaxAge,
			expected: false,
		},
		{
			name: "zero FetchedAt",
			input: &types.StreamAndDuration{
				URL:       testAudioURL,
				Duration:  "120",
				FetchedAt: time.Time{},
			},
			maxAge:   StreamURLMaxAge,
			expected: false,
		},
		{
			name: "expired FetchedAt",
			input: &types.StreamAndDuration{
				URL:       testAudioURL,
				Duration:  "120",
				FetchedAt: time.Now().Add(-25 * time.Minute),
			},
			maxAge:   20 * time.Minute,
			expected: false,
		},
		{
			name: "fresh FetchedAt",
			input: &types.StreamAndDuration{
				URL:       testAudioURL,
				Duration:  "120",
				FetchedAt: time.Now().Add(-5 * time.Minute),
			},
			maxAge:   20 * time.Minute,
			expected: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.input.IsFresh(tc.maxAge)
			if got != tc.expected {
				t.Errorf("IsFresh() = %v, want %v", got, tc.expected)
			}
		})
	}
}

const (
	freshStreamURL     = "http://cached.example/stream"
	refetchedStreamURL = "http://refetched.example/stream"
	sharedStreamURL    = "http://shared.example/stream"
)

func TestSearchAndDownloadMusic_ReusesFreshStreamURL(t *testing.T) {
	configurePlaybackTests(t)

	var fetchCount atomic.Int32
	setFetchStub(t, func(context.Context, string, string) (*types.StreamAndDuration, error) {
		fetchCount.Add(1)
		return &types.StreamAndDuration{URL: "http://fresh.example/stream", Duration: "180", FetchedAt: time.Now()}, nil
	})
	setPlayerStub(t)
	setNoopFFmpeg(t)

	track := &types.PlaylistTrackObject{
		Track: &musicpb.Song{VideoId: "reuse-video"},
		StreamAndDuration: &types.StreamAndDuration{
			URL:       freshStreamURL,
			Duration:  "180",
			FetchedAt: time.Now().Add(-5 * time.Minute),
		},
	}

	msg := runPlayback(t, context.Background(), track)
	result, ok := msg.(types.SearchAndDownloadMusicMsg)
	if !ok {
		t.Fatalf("expected SearchAndDownloadMusicMsg, got %T", msg)
	}
	if result.Err != nil {
		t.Fatalf("unexpected error: %v", result.Err)
	}
	if got := fetchCount.Load(); got != 0 {
		t.Errorf("expected cached URL to be reused with no yt-dlp call, got %d fetch(es)", got)
	}
	if result.StreamAndDuration == nil || result.StreamAndDuration.URL != freshStreamURL {
		t.Errorf("expected cached stream URL, got %+v", result.StreamAndDuration)
	}
	if track.StreamAndDuration == nil || track.StreamAndDuration.URL != freshStreamURL {
		t.Errorf("expected stream URL to stay cached on the track, got %+v", track.StreamAndDuration)
	}
	if result.Player != nil {
		_ = result.Player.Close()
	}
}

func TestSearchAndDownloadMusic_RefetchesExpiredStreamURL(t *testing.T) {
	configurePlaybackTests(t)

	var fetchCount atomic.Int32
	setFetchStub(t, func(context.Context, string, string) (*types.StreamAndDuration, error) {
		fetchCount.Add(1)
		return &types.StreamAndDuration{URL: refetchedStreamURL, Duration: "180", FetchedAt: time.Now()}, nil
	})
	setPlayerStub(t)
	setNoopFFmpeg(t)

	track := &types.PlaylistTrackObject{
		Track: &musicpb.Song{VideoId: "expired-video"},
		StreamAndDuration: &types.StreamAndDuration{
			URL:       "http://stale.example/stream",
			Duration:  "180",
			FetchedAt: time.Now().Add(-(StreamURLMaxAge + time.Minute)),
		},
	}

	msg := runPlayback(t, context.Background(), track)
	result, ok := msg.(types.SearchAndDownloadMusicMsg)
	if !ok {
		t.Fatalf("expected SearchAndDownloadMusicMsg, got %T", msg)
	}
	if result.Err != nil {
		t.Fatalf("unexpected error: %v", result.Err)
	}
	if got := fetchCount.Load(); got != 1 {
		t.Errorf("expected exactly one yt-dlp fetch for expired URL, got %d", got)
	}
	if result.StreamAndDuration == nil || result.StreamAndDuration.URL != refetchedStreamURL {
		t.Errorf("expected freshly fetched stream URL, got %+v", result.StreamAndDuration)
	}
	if track.StreamAndDuration == nil || track.StreamAndDuration.URL != refetchedStreamURL {
		t.Errorf("expected freshly fetched URL to be cached on the track, got %+v", track.StreamAndDuration)
	}
	if result.Player != nil {
		_ = result.Player.Close()
	}
}

func TestSearchAndDownloadMusic_FetchFailureIsReported(t *testing.T) {
	configurePlaybackTests(t)

	fetchErr := errors.New("yt-dlp exploded")
	setFetchStub(t, func(context.Context, string, string) (*types.StreamAndDuration, error) {
		return nil, fetchErr
	})
	setPlayerStub(t)

	track := &types.PlaylistTrackObject{
		Track: &musicpb.Song{VideoId: "failing-video"},
	}

	msg := runPlayback(t, context.Background(), track)
	result, ok := msg.(types.SearchAndDownloadMusicMsg)
	if !ok {
		t.Fatalf("expected SearchAndDownloadMusicMsg, got %T", msg)
	}
	if !errors.Is(result.Err, fetchErr) {
		t.Fatalf("expected fetch error to be surfaced, got %v", result.Err)
	}
	if result.Player != nil {
		t.Errorf("expected no player when the stream URL lookup fails")
	}
	if track.StreamAndDuration != nil {
		t.Errorf("expected no cache to be stored on failure, got %+v", track.StreamAndDuration)
	}
}

func TestSearchAndDownloadMusic_CancelAfterFFmpegStartReclaimsResources(t *testing.T) {
	configurePlaybackTests(t)

	setFetchStub(t, func(context.Context, string, string) (*types.StreamAndDuration, error) {
		return &types.StreamAndDuration{URL: "http://cancel.example/stream", Duration: "180", FetchedAt: time.Now()}, nil
	})

	var playerCreated atomic.Bool
	setPlayerStubWithFlag(t, &playerCreated)

	// Cancel playback right after ffmpeg starts but before the player exists.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ffmpegStartedHook = func() { cancel() }

	proc := startSleepingFFmpeg(t, "cancel-mid-start")

	track := &types.PlaylistTrackObject{Track: &musicpb.Song{VideoId: "cancel-video"}}
	msg := runPlayback(t, ctx, track)

	if msg != nil {
		t.Errorf("expected canceled playback to report nothing, got %+v", msg)
	}
	if playerCreated.Load() {
		t.Error("expected no player to be created when canceled before player creation")
	}
	assertProcessExited(t, proc, "ffmpeg after mid-start cancel")

	logPath := filepath.Join(playbackLogDir(), "ffstderr.log")
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("expected ffstderr.log to exist: %v", err)
	}
	if err := os.Remove(logPath); err != nil {
		t.Errorf("expected ffstderr.log handle to be released after cleanup: %v", err)
	}
}

func TestSearchAndDownloadMusic_CancelBeforeFFmpegStartReleasesLog(t *testing.T) {
	configurePlaybackTests(t)

	setFetchStub(t, func(context.Context, string, string) (*types.StreamAndDuration, error) {
		return &types.StreamAndDuration{URL: "http://cancel.example/stream", Duration: "180", FetchedAt: time.Now()}, nil
	})
	setPlayerStub(t)
	setNoopFFmpeg(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel between opening the log file and spawning ffmpeg.
	createLogFileHook = func(path string) (*os.File, error) {
		f, err := os.Create(path)
		cancel()
		return f, err
	}

	track := &types.PlaylistTrackObject{Track: &musicpb.Song{VideoId: "cancel-before-start"}}
	msg := runPlayback(t, ctx, track)
	if msg != nil {
		t.Errorf("expected canceled playback to report nothing, got %+v", msg)
	}

	logPath := filepath.Join(playbackLogDir(), "ffstderr.log")
	if err := os.Remove(logPath); err != nil {
		t.Errorf("expected ffstderr.log handle to be released after cleanup: %v", err)
	}
}

func TestPlayerCloseIsIdempotent(t *testing.T) {
	configurePlaybackTests(t)

	setFetchStub(t, func(context.Context, string, string) (*types.StreamAndDuration, error) {
		return &types.StreamAndDuration{URL: "http://close.example/stream", Duration: "180", FetchedAt: time.Now()}, nil
	})
	player := &fakeAudioPlayer{}
	newAudioPlayer = func(r io.Reader) (types.AudioPlayer, error) {
		player.reader = r
		return player, nil
	}

	proc := startSleepingFFmpeg(t, "close-once")

	track := &types.PlaylistTrackObject{Track: &musicpb.Song{VideoId: "close-video"}}
	msg := runPlayback(t, context.Background(), track)
	result, ok := msg.(types.SearchAndDownloadMusicMsg)
	if !ok || result.Player == nil {
		t.Fatalf("expected a player, got %T %+v", msg, msg)
	}

	if err := result.Player.Close(); err != nil {
		t.Fatalf("first close returned error: %v", err)
	}
	if err := result.Player.Close(); err != nil {
		t.Fatalf("second close returned error: %v", err)
	}

	if got := player.pauseCount(); got != 1 {
		t.Errorf("expected player to be paused exactly once, got %d", got)
	}
	assertProcessExited(t, proc, "ffmpeg after close")
	if _, err := os.Stat(filepath.Join(playbackLogDir(), "ffstderr.log")); err != nil {
		t.Fatalf("expected ffstderr.log to exist: %v", err)
	}
	if err := os.Remove(filepath.Join(playbackLogDir(), "ffstderr.log")); err != nil {
		t.Errorf("expected ffstderr.log handle to be closed by close(): %v", err)
	}
}

func TestSearchAndDownloadMusic_ConcurrentPlaysShareOneFetch(t *testing.T) {
	configurePlaybackTests(t)

	var fetchCount atomic.Int32
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	setFetchStub(t, func(context.Context, string, string) (*types.StreamAndDuration, error) {
		fetchCount.Add(1)
		entered <- struct{}{}
		<-release
		return &types.StreamAndDuration{URL: sharedStreamURL, Duration: "180", FetchedAt: time.Now()}, nil
	})

	trackA := &types.PlaylistTrackObject{Track: &musicpb.Song{VideoId: "shared-video"}}
	trackB := &types.PlaylistTrackObject{Track: &musicpb.Song{VideoId: "shared-video"}}

	var urlA, urlB string
	var waitGroup sync.WaitGroup
	waitGroup.Go(func() {
		resolved, err := resolveStreamURL(context.Background(), trackA, &CoreDepsPath{YtDlp: "unused"})
		if err == nil {
			urlA = resolved.URL
		}
	})
	<-entered // first request is now in-flight

	waitGroup.Go(func() {
		resolved, err := resolveStreamURL(context.Background(), trackB, &CoreDepsPath{YtDlp: "unused"})
		if err == nil {
			urlB = resolved.URL
		}
	})

	// Give the second request a moment to join the in-flight lookup.
	time.Sleep(50 * time.Millisecond)
	close(release)
	waitGroup.Wait()

	if got := fetchCount.Load(); got != 1 {
		t.Errorf("expected concurrent plays to share a single fetch, got %d", got)
	}
	if urlA != sharedStreamURL || urlB != sharedStreamURL {
		t.Errorf("expected both requests to receive the shared URL, got %q and %q", urlA, urlB)
	}
	if trackB.StreamAndDuration == nil || trackB.StreamAndDuration.URL != sharedStreamURL {
		t.Errorf("expected shared URL to be cached on the second track, got %+v", trackB.StreamAndDuration)
	}
}

func TestBuildFFmpegArgs(t *testing.T) {
	args := buildFFmpegArgs(&types.StreamAndDuration{
		URL:         "http://example.com/stream",
		HTTPHeaders: map[string]string{"Cookie": "a=b"},
	})
	if !slices.Contains(args, "http://example.com/stream") {
		t.Errorf("expected ffmpeg args to contain stream URL, got %v", args)
	}
	if !slices.Contains(args, "pipe:1") {
		t.Errorf("expected ffmpeg args to output to pipe:1, got %v", args)
	}
	if !slices.Contains(args, "-headers") {
		t.Errorf("expected ffmpeg args to forward HTTP headers, got %v", args)
	}
}

// --- test helpers ---------------------------------------------------------

type fakeAudioPlayer struct {
	mu     sync.Mutex
	reader io.Reader
	plays  int
	pauses int
}

func (f *fakeAudioPlayer) Play() {
	f.mu.Lock()
	f.plays++
	f.mu.Unlock()
}

func (f *fakeAudioPlayer) Pause() {
	f.mu.Lock()
	f.pauses++
	f.mu.Unlock()
}

func (f *fakeAudioPlayer) IsPlaying() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.plays > f.pauses
}

func (f *fakeAudioPlayer) pauseCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pauses
}

var (
	defaultExecCommandFn = execCommand
	defaultFetchFn       = fetchStreamURL
)

func resetPlaybackTestHooks() {
	if defaultExecCommandFn != nil {
		execCommand = defaultExecCommandFn
	}
	fetchStreamURL = defaultFetchFn
	createLogFileHook = nil
	newAudioPlayer = newOtoAudioPlayer
	ffmpegStartedHook = nil
	setTestLogDir("")
	streamFetchMu.Lock()
	streamFetches = map[string]*streamFetch{}
	streamFetchMu.Unlock()
}

// configurePlaybackTests makes the package hooks safe for tests that never
// stored the real defaults (they run after another test has already swapped
// them) and points log output at a per-test directory.
func configurePlaybackTests(t *testing.T) {
	t.Helper()
	if defaultExecCommandFn == nil {
		defaultExecCommandFn = execCommand
	}
	if defaultFetchFn == nil {
		defaultFetchFn = fetchStreamURL
	}
	setTestLogDir(t.TempDir())
	t.Cleanup(resetPlaybackTestHooks)
}

func setFetchStub(t *testing.T, fn func(context.Context, string, string) (*types.StreamAndDuration, error)) {
	t.Helper()
	fetchStreamURL = fn
}

func setPlayerStub(t *testing.T) {
	t.Helper()
	newAudioPlayer = func(io.Reader) (types.AudioPlayer, error) { return &fakeAudioPlayer{}, nil }
}

func setPlayerStubWithFlag(t *testing.T, created *atomic.Bool) {
	t.Helper()
	newAudioPlayer = func(io.Reader) (types.AudioPlayer, error) {
		created.Store(true)
		return &fakeAudioPlayer{}, nil
	}
}

func runPlayback(t *testing.T, ctx context.Context, track *types.PlaylistTrackObject) tea.Msg {
	t.Helper()
	cmd := SearchAndDownloadMusic(ctx, track, &CoreDepsPath{FFmpeg: "fake-ffmpeg", YtDlp: "fake-ytdlp"})
	if cmd == nil {
		t.Fatal("expected non-nil tea.Cmd")
	}
	return cmd()
}

func setTestLogDir(dir string) {
	if dir == "" {
		config.SetConfig(&config.Config{})
		return
	}
	config.SetConfig(&config.Config{DebugDir: &dir})
}

// setNoopFFmpeg points execCommand at a helper process that exits immediately
// so the rest of the playback pipeline can be exercised without real ffmpeg.
func setNoopFFmpeg(t *testing.T) {
	t.Helper()
	execCommand = func(_ context.Context, _ string, _ ...string) (*exec.Cmd, error) {
		// Use the plain constructor: the helper must outlive a canceled parent
		// context only until Start/Wait, which the test drives explicitly.
		return exec.Command(os.Args[0], "-test.run=TestHelperNoopProcess", "--"), nil
	}
}

// fakeYtDlpExecutable builds a real helper executable that echoes output as
// yt-dlp would, or fails when output is empty. It returns the executable path.
func fakeYtDlpExecutable(t *testing.T, output string) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	code := `package main

import (
	"fmt"
	"os"
)

func main() {
	out := os.Getenv("FAKE_YTDLP_OUTPUT")
	if out == "" {
		fmt.Fprintln(os.Stderr, "fake yt-dlp failure")
		os.Exit(1)
	}
	fmt.Print(out)
}
`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatalf("failed to write fake yt-dlp source: %v", err)
	}
	exe := filepath.Join(dir, "fake-yt-dlp")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	build := exec.Command("go", "build", "-o", exe, src)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("failed to build fake yt-dlp: %v%s", err, out)
	}
	t.Setenv("FAKE_YTDLP_OUTPUT", output)
	return exe
}

// startSleepingFFmpeg points execCommand at a real subprocess that sleeps until
// killed. The returned handle exposes the started process once the code under
// test has called Start, so tests can assert it is not left behind. The command
// is deliberately not context-bound: only the playback cleanup may stop it.
func startSleepingFFmpeg(t *testing.T, id string) *ffmpegProcessHandle {
	t.Helper()
	handle := &ffmpegProcessHandle{}
	execCommand = func(_ context.Context, _ string, _ ...string) (*exec.Cmd, error) {
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperSleepProcess", "--", id)
		handle.setCmd(cmd)
		return cmd, nil
	}
	t.Cleanup(func() {
		if proc := handle.Process(); proc != nil {
			_ = proc.Kill()
		}
	})
	return handle
}

type ffmpegProcessHandle struct {
	mu  sync.Mutex
	cmd *exec.Cmd
}

func (h *ffmpegProcessHandle) setCmd(cmd *exec.Cmd) {
	h.mu.Lock()
	h.cmd = cmd
	h.mu.Unlock()
}

func (h *ffmpegProcessHandle) Process() *os.Process {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cmd == nil {
		return nil
	}
	return h.cmd.Process
}

func assertProcessExited(t *testing.T, handle *ffmpegProcessHandle, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		proc := handle.Process()
		if proc != nil && !processAlive(proc.Pid) {
			return
		}
		if time.Now().After(deadline) {
			if proc == nil {
				t.Fatalf("%s never started", what)
			}
			t.Errorf("%s is still running after cleanup", what)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHelperNoopProcess(t *testing.T) {
	if !isHelperProcess() {
		return
	}
	os.Exit(0)
}

func TestHelperSleepProcess(t *testing.T) {
	if !isHelperProcess() {
		return
	}
	time.Sleep(10 * time.Minute)
	os.Exit(0)
}

func isHelperProcess() bool {
	return slices.Contains(os.Args, "--")
}

func TestGetStreamURLAndDuration_UsesFakeExecutable(t *testing.T) {
	configurePlaybackTests(t)

	// A fake yt-dlp executable (a copy of this test binary in helper mode)
	// proves the real yt-dlp path parses stdout without any network access.
	exe := fakeYtDlpExecutable(t, `{"url":"http://fake.example/stream","duration":181.9,"http_headers":{"User-Agent":"fake"}}`)

	result, err := GetStreamURLAndDuration(context.Background(), "fake-video", exe)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.URL != "http://fake.example/stream" {
		t.Errorf("URL = %q, want fake stream URL", result.URL)
	}
	if result.Duration != "181" {
		t.Errorf("Duration = %q, want 181", result.Duration)
	}
	if result.HTTPHeaders["User-Agent"] != "fake" {
		t.Errorf("expected HTTP headers to be parsed, got %+v", result.HTTPHeaders)
	}
	if result.FetchedAt.IsZero() {
		t.Error("expected FetchedAt to be set")
	}
	if !result.IsFresh(StreamURLMaxAge) {
		t.Error("expected freshly fetched URL to be fresh")
	}
}

func TestGetStreamURLAndDuration_FailureIsReturned(t *testing.T) {
	configurePlaybackTests(t)

	exe := fakeYtDlpExecutable(t, "")

	result, err := GetStreamURLAndDuration(context.Background(), "fake-video", exe)
	if err == nil {
		t.Fatalf("expected an error when yt-dlp fails, got result %+v", result)
	}
	if result != nil {
		t.Errorf("expected nil result on failure, got %+v", result)
	}
}

func TestBuildYtDlpArgs(t *testing.T) {
	// Case 1: no cookie, non-verbose default
	args := buildYtDlpArgs("vid123", "", false)
	expectedTarget := "https://www.youtube.com/watch?v=vid123"
	if !slices.Contains(args, expectedTarget) {
		t.Errorf("expected args to contain target URL %s, got %v", expectedTarget, args)
	}
	if slices.Contains(args, "-v") {
		t.Errorf("expected default args to not contain -v, got %v", args)
	}
	if slices.Contains(args, "--cookies") {
		t.Errorf("expected args to not contain --cookies, got %v", args)
	}
	if slices.Contains(args, "--config-locations") {
		t.Errorf("expected args to not contain --config-locations, got %v", args)
	}

	// Case 2: with cookie and explicit verbose mode
	args = buildYtDlpArgs("vid123", "/path/to/cookie.txt", true)
	if !slices.Contains(args, "-v") {
		t.Errorf("expected verbose args to contain -v, got %v", args)
	}
	cookieIdx := slices.Index(args, "--cookies")
	if cookieIdx == -1 || cookieIdx+1 >= len(args) || args[cookieIdx+1] != "/path/to/cookie.txt" {
		t.Errorf("expected --cookies flag with cookie path, got %v", args)
	}
}

func TestBuildYtDlpFallbackArgs(t *testing.T) {
	args := buildYtDlpFallbackArgs("vid123", "/path/to/cookie.txt")
	if !slices.Contains(args, "--ignore-config") {
		t.Errorf("expected fallback args to contain --ignore-config, got %v", args)
	}
	if !slices.Contains(args, "https://www.youtube.com/watch?v=vid123") {
		t.Errorf("expected fallback args to contain target URL, got %v", args)
	}
	cookieIdx := slices.Index(args, "--cookies")
	if cookieIdx == -1 || cookieIdx+1 >= len(args) || args[cookieIdx+1] != "/path/to/cookie.txt" {
		t.Errorf("expected fallback args to contain --cookies flag, got %v", args)
	}
}
