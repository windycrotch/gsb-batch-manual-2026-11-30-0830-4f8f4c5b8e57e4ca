package main

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- fake audio process -------------------------------------------------

// fakeAudio is an injectable audioProcess that records whether it was killed.
type fakeAudio struct {
	mu     sync.Mutex
	killed bool
	kills  int
}

func (f *fakeAudio) Kill() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = true
	f.kills++
	return nil
}

func (f *fakeAudio) wasKilled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.killed
}

// fakeAudioRig swaps the package-level audio/decode hooks for fakes and
// restores them when the test finishes. Every started process is recorded so a
// test can assert that no audio process is left alive.
type fakeAudioRig struct {
	t       *testing.T
	mu      sync.Mutex
	started []*fakeAudio
	oldKill func(audioProcess)
	oldStar func(string) (audioProcess, string)
	oldDec  func(string) ([]WallImage, int, bool, error)
}

func newFakeAudioRig(t *testing.T) *fakeAudioRig {
	t.Helper()
	rig := &fakeAudioRig{t: t, oldKill: audioKiller, oldStar: audioStarter, oldDec: decodeVideoFrames}
	audioStarter = func(string) (audioProcess, string) {
		rig.mu.Lock()
		defer rig.mu.Unlock()
		f := &fakeAudio{}
		rig.started = append(rig.started, f)
		return f, "fakeplayer"
	}
	audioKiller = func(p audioProcess) {
		if p != nil {
			_ = p.Kill()
		}
	}
	t.Cleanup(func() {
		audioKiller = rig.oldKill
		audioStarter = rig.oldStar
		decodeVideoFrames = rig.oldDec
	})
	return rig
}

func (r *fakeAudioRig) startedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.started)
}

// liveProcesses returns how many of the started fakes have not been killed.
func (r *fakeAudioRig) liveProcesses() []*fakeAudio {
	r.mu.Lock()
	defer r.mu.Unlock()
	var live []*fakeAudio
	for _, f := range r.started {
		if !f.wasKilled() {
			live = append(live, f)
		}
	}
	return live
}

// fakeMp4Decoder builds deterministic frames so mp4 playback needs no ffmpeg.
func fakeMp4Decoder(fps int, audio bool) func(string) ([]WallImage, int, bool, error) {
	return func(string) ([]WallImage, int, bool, error) {
		frames := []WallImage{
			makeWallImage([]string{"f1"}, 0, 0),
			makeWallImage([]string{"f2"}, 0, 0),
			makeWallImage([]string{"f3"}, 0, 0),
		}
		return frames, fps, audio, nil
	}
}

// ---- helpers -----------------------------------------------------------

func mustNoLiveAudio(t *testing.T, rig *fakeAudioRig) {
	t.Helper()
	if live := rig.liveProcesses(); len(live) != 0 {
		t.Fatalf("%d audio process(es) still alive", len(live))
	}
}

// playFakeMp4 writes clip.mp4 into home and plays it at (x,y) using the fake
// decoder and fake audio starter.
func playFakeMp4(t *testing.T, home string, x, y int) *fakeAudioRig {
	t.Helper()
	if home == "" {
		home = t.TempDir()
	}
	t.Setenv("HOME", home)
	rig := newFakeAudioRig(t)
	decodeVideoFrames = fakeMp4Decoder(10, true)
	if err := os.WriteFile(filepath.Join(home, "clip.mp4"), []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := cmdVideo([]string{"play", "clip.mp4", strconv.Itoa(x), strconv.Itoa(y)}); code != 0 {
		t.Fatalf("video play failed: %s", out)
	}
	return rig
}

func useWorldSnapshot(t *testing.T) {
	t.Helper()
	snap := snapshotWorldTest()
	t.Cleanup(func() { restoreWorldTest(snap) })
}

// ---- floor binding ------------------------------------------------------

// TestNewWorldClearsAllMedia verifies that generating a new world discards
// media from every floor and releases any audio process.
func TestNewWorldClearsAllMedia(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)

	initWorld(21, 3, 555)
	rig := playFakeMp4(t, "", 2, 2)
	mediaMu.Lock()
	floorMedia[9] = &floorMediaState{Images: []WallImage{makeWallImage([]string{"OLD"}, 9, 9)}}
	mediaMu.Unlock()

	initWorld(15, 1, 1)
	mustNoLiveAudio(t, rig)
	imgs, vs := currentMediaCopy()
	if len(imgs) != 0 || len(vs) != 0 {
		t.Fatalf("new world kept media: imgs=%+v vids=%+v", imgs, vs)
	}
	mediaMu.RLock()
	parked := len(floorMedia)
	mediaMu.RUnlock()
	if parked != 0 {
		t.Fatalf("new world kept %d parked floor media sets", parked)
	}
}

func TestMediaFollowsFloor(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)

	initWorld(21, 3, 4242)
	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"F1"}, 4, 4))
	mediaMu.Unlock()

	if _, code := cmdLevel([]string{"2"}); code != 0 {
		t.Fatalf("switch to floor 2 failed")
	}
	imgs, _ := currentMediaCopy()
	if len(imgs) != 0 {
		t.Fatalf("floor 2 should start with no media, got %+v", imgs)
	}
	if _, _, im := imgLinkAt(4, 4); im != nil {
		t.Fatal("floor 1 image leaked onto floor 2")
	}

	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"F2"}, 7, 7))
	mediaMu.Unlock()

	// Back to floor 1: only its own media is visible again.
	if _, code := cmdLevel([]string{"1"}); code != 0 {
		t.Fatalf("switch back to floor 1 failed")
	}
	if _, _, im := imgLinkAt(4, 4); im == nil {
		t.Fatal("floor 1 image should be restored on return")
	}
	if _, _, im := imgLinkAt(7, 7); im != nil {
		t.Fatal("floor 2 image must not appear on floor 1")
	}
	imgs, _ = currentMediaCopy()
	if len(imgs) != 1 || imgs[0].X != 4 {
		t.Fatalf("floor 1 media set wrong: %+v", imgs)
	}
}

func TestSwitchFloorStopsAudio(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)

	initWorld(21, 3, 909)
	rig := playFakeMp4(t, "", 3, 3)
	if rig.startedCount() != 1 {
		t.Fatalf("expected one audio process, got %d", rig.startedCount())
	}
	if len(rig.liveProcesses()) != 1 {
		t.Fatal("audio process should be live while playing")
	}

	cmdLevel([]string{"2"})
	mustNoLiveAudio(t, rig)

	// Returning to floor 1 restores the video but it must be stopped/silent.
	cmdLevel([]string{"1"})
	_, vs := currentMediaCopy()
	if len(vs) != 1 {
		t.Fatalf("floor 1 video not restored: %+v", vs)
	}
	if vs[0].Playing {
		t.Fatal("restored video should not be playing")
	}
	if vs[0].Audio != nil {
		t.Fatal("restored video should not hold an audio process")
	}
	if rig.startedCount() != 1 {
		t.Fatalf("returning to a floor must not restart audio, started=%d", rig.startedCount())
	}
}

// ---- video stop / remove lifecycle --------------------------------------

func TestVideoStopKillsAudio(t *testing.T) {
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	rig := playFakeMp4(t, "", 2, 2)

	if out, code := cmdVideo([]string{"stop", "1"}); code != 0 {
		t.Fatalf("stop failed: %s", out)
	}
	mustNoLiveAudio(t, rig)
	_, vs := currentMediaCopy()
	if vs[0].Playing || vs[0].Audio != nil {
		t.Fatalf("stop must clear playback and audio: %+v", vs[0])
	}

	// Stopping again is reported clearly, not a crash.
	out, code := cmdVideo([]string{"stop", "1"})
	if code != 0 || !strings.Contains(strings.ToLower(out), "already stopped") {
		t.Fatalf("repeat stop should say it is already stopped: code=%d out=%q", code, out)
	}
}

func TestVideoRemoveKillsAudio(t *testing.T) {
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	rig := playFakeMp4(t, "", 2, 2)

	if out, code := cmdVideo([]string{"remove", "1"}); code != 0 {
		t.Fatalf("remove failed: %s", out)
	}
	mustNoLiveAudio(t, rig)
	if _, vs := currentMediaCopy(); len(vs) != 0 {
		t.Fatalf("video not removed: %+v", vs)
	}
}

func TestVideoRemoveAllKillsAudio(t *testing.T) {
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	rig := playFakeMp4(t, "", 1, 1)
	// A second, hand-built playing video with its own audio handle.
	extra := &fakeAudio{}
	mediaMu.Lock()
	videos = append(videos, Video{X: 2, Y: 2, Playing: true, Audio: extra})
	mediaMu.Unlock()

	if out, code := cmdVideo([]string{"remove", "all"}); code != 0 {
		t.Fatalf("remove all failed: %s", out)
	}
	mustNoLiveAudio(t, rig)
	if !extra.wasKilled() {
		t.Fatal("hand-built video audio was not killed")
	}
	if _, vs := currentMediaCopy(); len(vs) != 0 {
		t.Fatalf("videos not cleared: %+v", vs)
	}
}

func TestVideoStopAllKillsAudio(t *testing.T) {
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	rig := playFakeMp4(t, "", 1, 1)

	out, code := cmdVideo([]string{"stop"})
	if code != 0 {
		t.Fatalf("stop all failed: %s", out)
	}
	mustNoLiveAudio(t, rig)
	if _, vs := currentMediaCopy(); vs[0].Audio != nil || vs[0].Playing {
		t.Fatalf("stop all left playback state: %+v", vs[0])
	}
}

func TestVideoShutdownKillsAudio(t *testing.T) {
	mediaResetAll()
	rig := playFakeMp4(t, "", 1, 1)
	mediaShutdown()
	mustNoLiveAudio(t, rig)
	if _, vs := currentMediaCopy(); len(vs) != 0 {
		t.Fatalf("shutdown left videos: %+v", vs)
	}
}

// TestStopAudioKillsProcess exercises the production audioKiller (stopAudio)
// rather than the injected fake, proving the real path actually kills.
func TestStopAudioKillsProcess(t *testing.T) {
	p := &fakeAudio{}
	stopAudio(p)
	if !p.wasKilled() {
		t.Fatal("production stopAudio did not kill the process")
	}
	// A nil handle must be a safe no-op.
	stopAudio(nil)
}

func TestMediaResetAllKillsParkedAudio(t *testing.T) {
	// A video parked on another floor must also be released when the world is
	// discarded.
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	live := &fakeAudio{}
	parked := &fakeAudio{}
	mediaMu.Lock()
	videos = []Video{{X: 1, Y: 1, Playing: true, Audio: live}}
	floorMedia[7] = &floorMediaState{Videos: []Video{{X: 2, Y: 2, Playing: true, Audio: parked}}}
	mediaMu.Unlock()

	mediaResetAll()
	if !live.wasKilled() || !parked.wasKilled() {
		t.Fatalf("reset must kill live and parked audio (live=%v parked=%v)", live.wasKilled(), parked.wasKilled())
	}
}

// ---- delete / invalid id diagnostics ------------------------------------

func TestMediaRemoveInvalidIDs(t *testing.T) {
	mediaResetAll()
	t.Cleanup(mediaResetAll)

	cases := []struct {
		name string
		run  func() (string, int)
	}{
		{"img remove empty", func() (string, int) { return cmdImg([]string{"remove", "3"}) }},
		{"img remove negative", func() (string, int) { return cmdImg([]string{"remove", "-1"}) }},
		{"img remove garbage", func() (string, int) { return cmdImg([]string{"remove", "abc"}) }},
		{"video stop empty", func() (string, int) { return cmdVideo([]string{"stop", "1"}) }},
		{"video remove empty", func() (string, int) { return cmdVideo([]string{"remove", "2"}) }},
		{"video remove garbage", func() (string, int) { return cmdVideo([]string{"remove", "x"}) }},
	}
	for _, c := range cases {
		out, code := c.run()
		if code == 0 || out == "" {
			t.Fatalf("%s: expected an error message, got code=%d out=%q", c.name, code, out)
		}
	}

	// Stop-all and remove-all on empty lists must succeed with a clear message.
	if out, code := cmdVideo([]string{"stop"}); code != 0 || !strings.Contains(strings.ToLower(out), "no videos") {
		t.Fatalf("stop-all on empty: code=%d out=%q", code, out)
	}
	if out, code := cmdImg([]string{"remove", "all"}); code != 0 {
		t.Fatalf("img remove all on empty: code=%d out=%q", code, out)
	}
	if out, code := cmdVideo([]string{"remove", "all"}); code != 0 {
		t.Fatalf("video remove all on empty: code=%d out=%q", code, out)
	}
}

// ---- save / load --------------------------------------------------------

// saveFloorTestWorld builds a small world with an image on floor 1 and an
// image+video on floor 2, leaving floor 2 active.
func saveFloorTestWorld(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	mediaResetAll()
	initWorld(21, 3, 7777)
	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"ONE"}, 2, 2))
	mediaMu.Unlock()
	cmdLevel([]string{"2"})
	if err := os.WriteFile(filepath.Join(home, "c.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"TWO"}, 5, 5))
	mediaMu.Unlock()
	newFakeAudioRig(t)
	decodeVideoFrames = fakeMp4Decoder(10, false)
	if out, code := cmdVideo([]string{"play", "c.mp4", "6", "6"}); code != 0 {
		t.Fatalf("video play: %s", out)
	}
	return home
}

func TestSingleFloorSaveLoadReplacesMedia(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	saveFloorTestWorld(t)

	// Save the active floor 2 (image TWO + video).
	if out, code := cmdLevel([]string{"save", "2", "twosave"}); code != 0 {
		t.Fatalf("level save failed: %s", out)
	}

	// Change media on the current floor, then load the save into floor 2.
	cmdImg([]string{"remove", "all"})
	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"INTRUDER"}, 9, 9))
	mediaMu.Unlock()

	if out, code := cmdLevel([]string{"load", "twosave", "2"}); code != 0 {
		t.Fatalf("level load failed: %s", out)
	}
	imgs, vs := currentMediaCopy()
	if len(imgs) != 1 || strings.Join(imgs[0].Lines, "") != "TWO" {
		t.Fatalf("media should be replaced, not appended: %+v", imgs)
	}
	if len(vs) != 1 {
		t.Fatalf("video should be restored from the single-floor save: %+v", vs)
	}
	if vs[0].Playing || vs[0].Audio != nil {
		t.Fatalf("restored video must be stopped and silent: %+v", vs[0])
	}
}

func TestLoadReplacesNotAppends(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	home := t.TempDir()
	t.Setenv("HOME", home)
	gameMap.regenSeed(21, 21)
	currentFloor = 1
	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"A"}, 1, 1))
	mediaMu.Unlock()
	if out, code := cmdSave([]string{"single"}); code != 0 {
		t.Fatalf("save failed: %s", out)
	}

	// Add more media and a playing video, then load.
	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"B"}, 2, 2))
	mediaMu.Unlock()
	rig := playFakeMp4(t, home, 3, 3)

	if out, code := cmdLoad([]string{"single"}); code != 0 {
		t.Fatalf("load failed: %s", out)
	}
	mustNoLiveAudio(t, rig)
	imgs, vs := currentMediaCopy()
	if len(imgs) != 1 || strings.Join(imgs[0].Lines, "") != "A" {
		t.Fatalf("media should be replaced, not appended: %+v", imgs)
	}
	if len(vs) != 0 {
		t.Fatalf("media not in the save must be gone: %+v", vs)
	}
}

func TestWorldSaveLoadPerFloorMedia(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	saveFloorTestWorld(t)

	if out, code := cmdSave([]string{"world"}); code != 0 {
		t.Fatalf("world save failed: %s", out)
	}
	mediaResetAll()
	initWorld(15, 1, 1)
	mediaMu.Lock()
	wallImages = append(wallImages, makeWallImage([]string{"STALE"}, 0, 0))
	mediaMu.Unlock()

	if out, code := cmdLoad([]string{"world"}); code != 0 {
		t.Fatalf("world load failed: %s", out)
	}
	// Active floor was 2.
	imgs, _ := currentMediaCopy()
	if len(imgs) != 1 || strings.Join(imgs[0].Lines, "") != "TWO" {
		t.Fatalf("active floor media not restored: %+v", imgs)
	}
	if _, _, im := imgLinkAt(0, 0); im != nil {
		t.Fatal("stale media survived the world load")
	}
	// Floor 1 media must be parked and reappear when switching.
	cmdLevel([]string{"1"})
	imgs, _ = currentMediaCopy()
	if len(imgs) != 1 || strings.Join(imgs[0].Lines, "") != "ONE" {
		t.Fatalf("floor 1 media not restored on switch: %+v", imgs)
	}
	if _, vs := currentMediaCopy(); len(vs) != 0 {
		t.Fatalf("floor 1 should have no videos: %+v", vs)
	}
	cmdLevel([]string{"2"})
	_, vs := currentMediaCopy()
	if len(vs) != 1 {
		t.Fatalf("floor 2 video not restored: %+v", vs)
	}
	if vs[0].Playing || vs[0].Audio != nil {
		t.Fatalf("restored video must be stopped and silent: %+v", vs[0])
	}
}

func TestRestoredVideoHasNoAudioProcess(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	home := t.TempDir()
	t.Setenv("HOME", home)
	gameMap.regenSeed(21, 21)
	currentFloor = 1
	// Build a saved video directly (no audio process in the file).
	frames := []WallImage{makeWallImage([]string{"v1"}, 0, 0), makeWallImage([]string{"v2"}, 0, 0)}
	mediaMu.Lock()
	videos = []Video{{X: 3, Y: 3, Frames: frames, Speed: 100 * time.Millisecond, Playing: true, FPS: 10, Audio: &fakeAudio{}}}
	mediaMu.Unlock()
	if out, code := cmdSave([]string{"vid"}); code != 0 {
		t.Fatalf("save failed: %s", out)
	}
	mediaResetAll()
	if out, code := cmdLoad([]string{"vid"}); code != 0 {
		t.Fatalf("load failed: %s", out)
	}
	_, vs := currentMediaCopy()
	if len(vs) != 1 || vs[0].Playing || vs[0].Audio != nil {
		t.Fatalf("restored video must be stopped with no audio: %+v", vs)
	}
}

// ---- corrupt save is atomic ---------------------------------------------

func TestCorruptMediaSaveLeavesWorldUntouched(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	home := t.TempDir()
	t.Setenv("HOME", home)
	gameMap.regenSeed(21, 21)
	currentFloor = 1
	mediaMu.Lock()
	wallImages = []WallImage{makeWallImage([]string{"KEEP"}, 4, 4)}
	mediaMu.Unlock()
	if out, code := cmdSave([]string{"good"}); code != 0 {
		t.Fatalf("save failed: %s", out)
	}
	path := filepath.Join(home, "good.rmap")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Append a corrupt media chunk (type 8) with a bogus payload.
	corrupt := appendChunk(append([]byte{}, raw...), chunkMedia, []byte("not-gob"))
	if err := os.WriteFile(path, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}

	oldFloor := currentFloor
	oldSeed := gameMap.seed

	out, code := cmdLoad([]string{"good"})
	if code == 0 {
		t.Fatalf("corrupt media should fail the load, got %q", out)
	}
	if currentFloor != oldFloor || gameMap.seed != oldSeed {
		t.Fatal("failed load mutated the world")
	}
	imgs, _ := currentMediaCopy()
	if len(imgs) != 1 || strings.Join(imgs[0].Lines, "") != "KEEP" {
		t.Fatalf("failed load mutated media: %+v", imgs)
	}
}

func TestCorruptWorldMediaLeavesWorldUntouched(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	home := t.TempDir()
	t.Setenv("HOME", home)
	initWorld(21, 2, 31337)
	mediaMu.Lock()
	wallImages = []WallImage{makeWallImage([]string{"KEEP"}, 4, 4)}
	mediaMu.Unlock()
	if out, code := cmdSave([]string{"w"}); code != 0 {
		t.Fatalf("world save failed: %s", out)
	}
	path := filepath.Join(home, "w.rmap")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Truncate the gob body so the world save cannot decode.
	if err := os.WriteFile(path, raw[:len(raw)-6], 0o644); err != nil {
		t.Fatal(err)
	}
	oldFloor := currentFloor
	out, code := cmdLoad([]string{"w"})
	if code == 0 {
		t.Fatalf("truncated world save should fail, got %q", out)
	}
	if currentFloor != oldFloor {
		t.Fatal("failed world load mutated state")
	}
	imgs, _ := currentMediaCopy()
	if len(imgs) != 1 || strings.Join(imgs[0].Lines, "") != "KEEP" {
		t.Fatalf("failed world load mutated media: %+v", imgs)
	}
}

// TestLegacyWorldMediaStillLoads verifies that a world save produced by the old
// format (single current-floor Media blob, no FloorMedia map) still restores.
func TestLegacyWorldMediaStillLoads(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)
	home := t.TempDir()
	t.Setenv("HOME", home)
	gameMap.regenSeed(21, 21)
	currentFloor = 1

	blob, err := encodeMediaState([]WallImage{makeWallImage([]string{"LEGACY"}, 3, 3)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	legacy := worldSaveData{
		FloorCount:   1,
		DefaultSize:  21,
		CurrentFloor: 1,
		Floors:       map[int]floorSaveData{1: encodeFloor(gameMap)},
		Doors:        map[int][]Door{1: {}},
		Player:       savedPlayerState{X: player.x, Y: player.y},
		Media:        blob, // legacy field only
	}
	var body bytes.Buffer
	if err := gob.NewEncoder(&body).Encode(legacy); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 22)
	copy(buf, rmapMagic)
	buf[5] = worldVersion
	binary.LittleEndian.PutUint64(buf[6:], uint64(gameMap.seed))
	buf = append(buf, body.Bytes()...)
	path := filepath.Join(home, "legacy.rmap")
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}

	if out, code := cmdLoad([]string{"legacy"}); code != 0 {
		t.Fatalf("legacy world load failed: %s", out)
	}
	imgs, _ := currentMediaCopy()
	if len(imgs) != 1 || strings.Join(imgs[0].Lines, "") != "LEGACY" {
		t.Fatalf("legacy media not restored: %+v", imgs)
	}
}

// ---- concurrency --------------------------------------------------------// TestConcurrentMediaAccess hammers the media store from render-like readers
// and command-like writers. Run with -race to catch torn slices.
func TestConcurrentMediaAccess(t *testing.T) {
	useWorldSnapshot(t)
	mediaResetAll()
	t.Cleanup(mediaResetAll)

	mediaMu.Lock()
	for f := 1; f <= 5; f++ {
		floorMedia[f] = &floorMediaState{Images: []WallImage{makeWallImage([]string{"S"}, f, f)}}
	}
	mediaMu.Unlock()

	const readers, writers, iters = 6, 3, 300
	var wg sync.WaitGroup
	stop := make(chan struct{})

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				// Must never observe a half-updated slice.
				_, _, _ = imgLinkAt(1, 1)
				currentMediaCopy()
				cmdImg([]string{"list"})
			}
		}()
	}

	var wwg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wwg.Add(1)
		go func(id int) {
			defer wwg.Done()
			for i := 0; i < iters; i++ {
				switch i % 4 {
				case 0:
					cmdImg([]string{"load", "does-not-exist.txt", "1", "1"})
				case 1:
					mediaMu.Lock()
					wallImages = append(wallImages, makeWallImage([]string{"X"}, i, id))
					mediaMu.Unlock()
				case 2:
					cmdImg([]string{"remove", "all"})
				case 3:
					mediaSwitchFloor(1, 2)
					mediaSwitchFloor(2, 1)
				}
			}
		}(w)
	}

	wwg.Wait()
	close(stop)
	wg.Wait()
}
