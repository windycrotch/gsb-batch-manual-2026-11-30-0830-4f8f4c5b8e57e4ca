package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ebitengine/oto/v3"
	"github.com/kumneger0/yt-tracks/internal/command"
	"github.com/kumneger0/yt-tracks/internal/config"
	"github.com/kumneger0/yt-tracks/internal/cookie"
	"github.com/kumneger0/yt-tracks/internal/types"
	"github.com/smallnest/ringbuffer"
)

var otoContext *oto.Context
var once sync.Once

func getOtoContext() (*oto.Context, chan struct{}, error) {
	var readyChan chan struct{}
	var ctxErr error
	once.Do(func() {
		ctx, ready, err := oto.NewContext(&oto.NewContextOptions{
			SampleRate:   44100,
			ChannelCount: 2,
			BufferSize:   0,
			Format:       oto.FormatSignedInt16LE,
		})
		readyChan = ready
		ctxErr = err
		otoContext = ctx
	})
	return otoContext, readyChan, ctxErr
}

type CoreDepsPath struct {
	FFmpeg string
	YtDlp  string
}

const (
	StreamURLMaxAge = 20 * time.Minute

	ytDlpTimeout          = 45 * time.Second
	ffmpegShutdownTimeout = 2 * time.Second
	ffmpegPCMBufferSize   = 1024 * 1024 * 5
)

var (
	// ErrPlaybackCanceled is the sentinel reason used when a playback session is
	// torn down because the user canceled it. It is never surfaced as a playback
	// failure: callers receive no message at all for canceled sessions.
	ErrPlaybackCanceled = errors.New("playback canceled")

	errPlayerClosed = errors.New("player closed")

	// createLogFileHook lets tests intercept log file creation.
	createLogFileHook func(path string) (*os.File, error)
)

// audioPlayerFactory creates the audio player that consumes the PCM stream
// produced by ffmpeg. It is a variable so tests can substitute a fake player and
// avoid touching a real audio device.
type audioPlayerFactory func(r io.Reader) (types.AudioPlayer, error)

var (
	// execCommand is the process spawner used for both yt-dlp and ffmpeg. Tests
	// replace it to run local helper processes instead of the real binaries.
	execCommand = command.ExecCommand

	// createLogFile opens the subprocess log files, honoring the test hook.
	createLogFile = func(path string) (*os.File, error) {
		if createLogFileHook != nil {
			return createLogFileHook(path)
		}
		return os.Create(path)
	}

	// fetchStreamURL performs the yt-dlp lookup. Tests replace it so stream
	// caching and failure paths can be exercised without network access.
	fetchStreamURL = GetStreamURLAndDuration

	// ffmpegStartedHook runs immediately after the ffmpeg process has been
	// started. Tests use it to cancel playback at that exact point.
	ffmpegStartedHook func()

	newAudioPlayer audioPlayerFactory = newOtoAudioPlayer
)

func newOtoAudioPlayer(source io.Reader) (types.AudioPlayer, error) {
	otoCtx, ready, err := getOtoContext()
	if err != nil {
		return nil, err
	}
	if ready != nil {
		<-ready
	}
	player := otoCtx.NewPlayer(source)
	player.SetBufferSize(0)
	return player, nil
}

// SearchAndDownloadMusic streams or downloads music for the given track.
func SearchAndDownloadMusic(
	ctx context.Context,
	track *types.PlaylistTrackObject,
	coreDepsPath *CoreDepsPath,
) tea.Cmd {
	return SearchAndDownloadMusicForGeneration(ctx, track, coreDepsPath, 0)
}

// SearchAndDownloadMusicForGeneration is SearchAndDownloadMusic tagged with a
// caller-assigned generation. The generation is echoed on the resulting message
// so the UI can discard results from superseded playback requests.
func SearchAndDownloadMusicForGeneration(
	ctx context.Context,
	track *types.PlaylistTrackObject,
	coreDepsPath *CoreDepsPath,
	generation uint64,
) tea.Cmd {
	return func() tea.Msg {
		msg := searchAndDownloadMusic(ctx, track, coreDepsPath, newAudioPlayer)
		if result, ok := msg.(types.SearchAndDownloadMusicMsg); ok {
			result.PlaybackGeneration = generation
			return result
		}
		return msg
	}
}

//nolint:gocyclo
func searchAndDownloadMusic(
	ctx context.Context,
	track *types.PlaylistTrackObject,
	coreDepsPath *CoreDepsPath,
	factory audioPlayerFactory,
) tea.Msg {
	if track == nil || track.Track == nil {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}

	videoID := track.Track.VideoId

	if coreDepsPath == nil {
		return types.SearchAndDownloadMusicMsg{
			Player:  nil,
			VideoID: videoID,
			Err:     errors.New("failed to find necessary dependencies"),
		}
	}

	streamURL, err := resolveStreamURL(ctx, track, coreDepsPath)
	if err != nil {
		if ctx.Err() != nil {
			// The user moved on; this is a canceled request, not a playback
			// failure, so nothing is reported to the UI.
			return nil
		}
		slog.Error(err.Error())
		return types.SearchAndDownloadMusicMsg{
			Player:  nil,
			VideoID: videoID,
			Err:     err,
		}
	}
	if ctx.Err() != nil {
		return nil
	}

	ffStderr, err := createLogFile(filepath.Join(playbackLogDir(), "ffstderr.log"))
	if err != nil {
		slog.Error(err.Error())
		return types.SearchAndDownloadMusicMsg{
			Player:            nil,
			VideoID:           videoID,
			StreamAndDuration: streamURL,
			Err:               err,
		}
	}

	ffmpegCmd, err := execCommand(ctx, coreDepsPath.FFmpeg, buildFFmpegArgs(streamURL)...)
	if err != nil {
		_ = ffStderr.Close()
		if ctx.Err() != nil {
			return nil
		}
		slog.Error(err.Error())
		return types.SearchAndDownloadMusicMsg{
			Player:            nil,
			VideoID:           videoID,
			StreamAndDuration: streamURL,
			Err:               err,
		}
	}

	pipeReader, pipeWriter := ringbuffer.New(ffmpegPCMBufferSize).Pipe()
	ffmpegCmd.Stderr = ffStderr
	ffmpegCmd.Stdout = pipeWriter

	if err := ffmpegCmd.Start(); err != nil {
		_ = pipeWriter.Close()
		_ = pipeReader.Close()
		_ = ffStderr.Close()
		if ctx.Err() != nil {
			return nil
		}
		slog.Error(err.Error())
		return types.SearchAndDownloadMusicMsg{
			Player:            nil,
			VideoID:           videoID,
			StreamAndDuration: streamURL,
			Err:               err,
		}
	}

	session := &playbackSession{
		cmd:        ffmpegCmd,
		pipeReader: pipeReader,
		pipeWriter: pipeWriter,
		logFile:    ffStderr,
		waitDone:   make(chan struct{}),
	}
	go session.waitForFFmpeg()

	if ffmpegStartedHook != nil {
		ffmpegStartedHook()
	}

	// From here on every early return must go through session.close so that the
	// ffmpeg process, pipe and log file are always reclaimed.
	if ctx.Err() != nil {
		_ = session.close(ErrPlaybackCanceled)
		return nil
	}

	counter := &types.ByteCounterReader{R: pipeReader}
	player, err := factory(counter)
	if err != nil {
		_ = session.close(err)
		if ctx.Err() != nil {
			return nil
		}
		slog.Error(err.Error())
		return types.SearchAndDownloadMusicMsg{
			Player:            nil,
			VideoID:           videoID,
			StreamAndDuration: streamURL,
			Err:               err,
		}
	}
	session.setPlayer(player)

	if ctx.Err() != nil {
		_ = session.close(ErrPlaybackCanceled)
		return nil
	}

	player.Play()

	if ctx.Err() != nil {
		_ = session.close(ErrPlaybackCanceled)
		return nil
	}

	return types.SearchAndDownloadMusicMsg{
		Player: &types.Player{
			AudioPlayer:       player,
			ByteCounterReader: counter,
			Close: func() error {
				// Explicit teardown (track change, quit). The reason is only a
				// sentinel used to unblock the pipe, never surfaced as an error.
				return session.close(errPlayerClosed)
			},
		},
		VideoID:           videoID,
		StreamAndDuration: streamURL,
	}
}

func playbackLogDir() string {
	appConfig := config.GetConfig()
	if appConfig != nil && appConfig.DebugDir != nil {
		return *appConfig.DebugDir
	}
	return os.TempDir()
}

func buildFFmpegArgs(streamURL *types.StreamAndDuration) []string {
	var headersBuf strings.Builder
	if streamURL.HTTPHeaders != nil {
		for k, v := range streamURL.HTTPHeaders {
			fmt.Fprintf(&headersBuf, "%s: %s\r\n", k, v)
		}
	}

	ffArgs := []string{
		"-reconnect", "1",
		"-reconnect_streamed", "1",
		"-reconnect_delay_max", "5",
		"-reconnect_on_network_error", "1",
		"-reconnect_on_http_error", "1",
	}
	if h := headersBuf.String(); h != "" {
		ffArgs = append(ffArgs, "-headers", h)
	}
	ffArgs = append(ffArgs,
		"-i", streamURL.URL,
		"-f", "s16le",
		"-ac", "2",
		"-ar", "44100",
		"pipe:1",
	)
	return ffArgs
}

// playbackSession owns every resource created between starting ffmpeg and
// handing a player to the UI. close is idempotent: the teardown runs at most once
// no matter how many times it is called.
type playbackSession struct {
	cmd        *exec.Cmd
	pipeReader *ringbuffer.PipeReader
	pipeWriter *ringbuffer.PipeWriter
	logFile    *os.File

	playerMu sync.Mutex
	player   types.AudioPlayer

	waitDone  chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func (s *playbackSession) setPlayer(player types.AudioPlayer) {
	s.playerMu.Lock()
	s.player = player
	s.playerMu.Unlock()
}

func (s *playbackSession) waitForFFmpeg() {
	defer close(s.waitDone)
	err := s.cmd.Wait()
	if err != nil {
		slog.Info("ffmpeg exited", "err", err)
		_ = s.pipeWriter.CloseWithError(fmt.Errorf("ffmpeg: %w", err))
		return
	}
	_ = s.pipeWriter.Close()
}

// close terminates ffmpeg, unblocks and closes both ends of the PCM pipe, pauses
// the player and closes the ffmpeg log file. Repeated calls are no-ops.
func (s *playbackSession) close(reason error) error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		if s.cmd != nil && s.cmd.Process != nil {
			_ = command.KillProcess(s.cmd.Process)
		}
		// Closing the writer first unblocks os/exec's stdout copy goroutine (and
		// any reader waiting on the pipe) so that cmd.Wait can return below.
		_ = s.pipeWriter.CloseWithError(reason)
		_ = s.pipeReader.Close()

		s.playerMu.Lock()
		player := s.player
		s.playerMu.Unlock()
		if player != nil {
			// PauseAndStopReading also releases the player's hold on the reader;
			// plain Pause leaves a background reader running against a closed
			// pipe. The extra method is optional on the interface.
			if stopper, ok := player.(interface{ PauseAndStopReading() }); ok {
				stopper.PauseAndStopReading()
			} else {
				player.Pause()
			}
		}

		select {
		case <-s.waitDone:
		case <-time.After(ffmpegShutdownTimeout):
			slog.Warn("ffmpeg did not exit after being killed")
		}

		if s.logFile != nil {
			s.closeErr = s.logFile.Close()
		}
	})
	return s.closeErr
}

// resolveStreamURL returns a usable stream URL for the track, reusing the
// track-cached address while it is younger than StreamURLMaxAge. A freshly
// fetched address is written back to the track so later plays can reuse it.
func resolveStreamURL(
	ctx context.Context,
	track *types.PlaylistTrackObject,
	coreDepsPath *CoreDepsPath,
) (*types.StreamAndDuration, error) {
	if cached := track.StreamAndDuration; cached != nil && cached.IsFresh(StreamURLMaxAge) {
		return cached, nil
	}

	result, err := getStreamURLShared(ctx, track.Track.VideoId, coreDepsPath.YtDlp)
	if err != nil {
		return nil, err
	}
	if result == nil || result.URL == "" {
		return nil, fmt.Errorf("yt-dlp returned no stream url for video: %s", track.Track.VideoId)
	}

	track.StreamAndDuration = result
	return result, nil
}

// PrefetchStreamURL resolves a stream URL for a video that is about to be
// played. It shares the in-flight request map with playback so a prefetch and a
// play of the same video never launch two yt-dlp processes that could overwrite
// each other.
func PrefetchStreamURL(ctx context.Context, videoID string, ytdlpPath string) (*types.StreamAndDuration, error) {
	return getStreamURLShared(ctx, videoID, ytdlpPath)
}

// streamFetch tracks one in-flight yt-dlp request per video ID so that
// concurrent plays of the same track share a single lookup instead of racing
// each other.
type streamFetch struct {
	done   chan struct{}
	result *types.StreamAndDuration
	err    error
}

var (
	streamFetchMu sync.Mutex
	streamFetches = map[string]*streamFetch{}
)

func getStreamURLShared(ctx context.Context, videoID string, ytdlpPath string) (*types.StreamAndDuration, error) {
	streamFetchMu.Lock()
	if inFlight, ok := streamFetches[videoID]; ok {
		streamFetchMu.Unlock()
		return awaitStreamFetch(ctx, inFlight)
	}
	fetch := &streamFetch{done: make(chan struct{})}
	streamFetches[videoID] = fetch
	streamFetchMu.Unlock()

	// The shared request is detached from any single caller's context: a caller
	// that cancels (for example because the user skipped the track) must not
	// fail the lookup for anyone else waiting on it. GetStreamURLAndDuration
	// applies its own timeout.
	go func() {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ytDlpTimeout)
		defer cancel()
		fetch.result, fetch.err = fetchStreamURL(fetchCtx, videoID, ytdlpPath)

		// Publish the result before removing the entry so a caller that arrives
		// in between sees the completed fetch instead of starting a duplicate.
		close(fetch.done)
		streamFetchMu.Lock()
		delete(streamFetches, videoID)
		streamFetchMu.Unlock()
	}()

	return awaitStreamFetch(ctx, fetch)
}

func awaitStreamFetch(ctx context.Context, fetch *streamFetch) (*types.StreamAndDuration, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-fetch.done:
		return fetch.result, fetch.err
	}
}

func isYtDlpVerboseEnabled() bool {
	return os.Getenv("YT_TRACKS_YTDLP_VERBOSE") == "1"
}

func buildYtDlpArgs(videoID, cookiePath string, verbose bool) []string {
	targetURL := "https://www.youtube.com/watch?v=" + videoID
	args := []string{"-j", "--no-warnings"}
	if verbose {
		args = append(args, "-v")
	}

	if cookiePath != "" {
		args = append(args, "--cookies", cookiePath)
	}

	args = append(args, "-f", "ba[acodec=opus][tbr<=300]/ba[tbr<=300]/ba/b", targetURL)
	return args
}

func buildYtDlpFallbackArgs(videoID, cookiePath string) []string {
	targetURL := "https://www.youtube.com/watch?v=" + videoID
	fallbackArgs := []string{"--ignore-config", "-j", "--no-warnings", "-f", "ba[acodec=opus][tbr<=300]/ba[tbr<=300]/ba/b"}
	if cookiePath != "" {
		fallbackArgs = append(fallbackArgs, "--cookies", cookiePath)
	}
	fallbackArgs = append(fallbackArgs, targetURL)
	return fallbackArgs
}

func GetStreamURLAndDuration(ctx context.Context, videoID string, ytdlpPath string) (*types.StreamAndDuration, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, ytDlpTimeout)
	defer cancel()

	ytDlpError, err := createLogFile(filepath.Join(playbackLogDir(), "yt-dlp-error.log"))
	if err != nil {
		slog.Error(err.Error())
	}
	if ytDlpError != nil {
		defer func() {
			_ = ytDlpError.Close()
		}()
	}

	cookiePath := cookie.EnsureCookieFile()
	args := buildYtDlpArgs(videoID, cookiePath, isYtDlpVerboseEnabled())
	outBytes, err := runYtDlp(timeoutCtx, ytdlpPath, args, ytDlpError)
	if err != nil {
		slog.Error(err.Error())
		if timeoutCtx.Err() != nil {
			return nil, timeoutCtx.Err()
		}
		// Retry with the user's yt-dlp configuration ignored; a bad config is
		// one of the most common reasons the first attempt fails.
		fallbackCtx, fallbackCancel := context.WithTimeout(ctx, ytDlpTimeout)
		defer fallbackCancel()
		outBytes, err = runYtDlp(fallbackCtx, ytdlpPath, buildYtDlpFallbackArgs(videoID, cookiePath), ytDlpError)
		if err != nil {
			slog.Error(err.Error())
			return nil, fmt.Errorf("failed to fetch metadata using yt-dlp: %w", err)
		}
	}
	return parseYtDlpMetadata(videoID, outBytes)
}

func runYtDlp(ctx context.Context, ytdlpPath string, args []string, logFile *os.File) ([]byte, error) {
	cmd, err := execCommand(ctx, ytdlpPath, args...)
	if err != nil {
		return nil, err
	}
	if logFile != nil {
		cmd.Stderr = logFile
	}
	return cmd.Output()
}

func parseYtDlpMetadata(videoID string, outBytes []byte) (*types.StreamAndDuration, error) {
	var data struct {
		URL         string            `json:"url"`
		Duration    float64           `json:"duration"`
		HTTPHeaders map[string]string `json:"http_headers"`
	}
	if err := json.Unmarshal(outBytes, &data); err != nil {
		slog.Error(err.Error())
		return nil, fmt.Errorf("failed to parse yt-dlp metadata: %w", err)
	}

	if data.URL == "" {
		err := fmt.Errorf("empty stream url returned by yt-dlp for video: %s", videoID)
		slog.Error(err.Error())
		return nil, err
	}

	if data.HTTPHeaders == nil {
		data.HTTPHeaders = make(map[string]string)
	}
	cookieHeader := ""
	for key, value := range data.HTTPHeaders {
		if strings.EqualFold(key, "Cookie") {
			delete(data.HTTPHeaders, key)
			if cookieHeader == "" && strings.TrimSpace(value) != "" {
				cookieHeader = value
			}
		}
	}
	if cookieHeader == "" {
		cookieHeader = cookie.GetCookieHeader()
	}
	if cookieHeader != "" {
		data.HTTPHeaders["Cookie"] = cookieHeader
	}

	durationInSeconds := int64(data.Duration)
	return &types.StreamAndDuration{
		URL:         data.URL,
		Duration:    strconv.FormatInt(durationInSeconds, 10),
		HTTPHeaders: data.HTTPHeaders,
		FetchedAt:   time.Now(),
	}, nil
}
