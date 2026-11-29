package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const gateMasterNoVariant = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="subtitle_0",DEFAULT=NO,AUTOSELECT=YES,URI="index_vtt.m3u8"

`

const gateMasterWithVariant = `#EXTM3U
#EXT-X-VERSION:6
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="default",NAME="subtitle_0",DEFAULT=NO,AUTOSELECT=YES,URI="index_vtt.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=1234567,CODECS="avc1.640028,mp4a.40.2",SUBTITLES="default"
index.m3u8
`

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func subCfg(dir string) JobConfig {
	return JobConfig{OutDir: dir, SubMap: "2", SubLang: "en", SubName: "English", VCodec: "h264", ACodec: "aac", AChannels: 2, VMap: 0, AMap: 1}
}

// A complete subtitled ffmpeg output: master, media playlist and VTT playlist.
func writeSubbedOutput(t *testing.T, dir, master string) {
	t.Helper()
	writeFile(t, dir, "master.m3u8", master)
	writeFile(t, dir, "index.m3u8", "#EXTM3U\n#EXT-X-TARGETDURATION:6\nseg_0000.m4s\n")
	writeFile(t, dir, "index_vtt.m3u8", "#EXTM3U\n#EXT-X-TARGETDURATION:6\nseg_0000.vtt\n")
}

// Build must refuse while any required playlist is missing or incomplete, so
// the ready event cannot describe a stream the TV would 404 on.
func TestReadinessBuildRejectsIncompleteOutput(t *testing.T) {
	t.Run("entry missing", func(t *testing.T) {
		dir := t.TempDir()
		gate := newReadiness(JobConfig{OutDir: dir}, 0, "", nil)
		if err := gate.Build(); err == nil {
			t.Fatal("Build must fail when index.m3u8 does not exist")
		}
		if gate.IsReady() {
			t.Fatal("failed Build must not mark ready")
		}
	})

	t.Run("entry empty (still being written)", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "index.m3u8", "")
		gate := newReadiness(JobConfig{OutDir: dir}, 0, "", nil)
		if err := gate.Build(); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("want empty-playlist error, got %v", err)
		}
	})

	t.Run("entry missing header", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "index.m3u8", "seg_0000.m4s\n")
		gate := newReadiness(JobConfig{OutDir: dir}, 0, "", nil)
		if err := gate.Build(); err == nil || !strings.Contains(err.Error(), "#EXTM3U") {
			t.Fatalf("want header error, got %v", err)
		}
	})

	t.Run("subs: vtt playlist missing", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "master.m3u8", gateMasterNoVariant)
		writeFile(t, dir, "index.m3u8", "#EXTM3U\nseg_0000.m4s\n")
		// index_vtt.m3u8 deliberately absent.
		gate := newReadiness(subCfg(dir), 7_000_000, "", nil)
		err := gate.Build()
		if err == nil || !strings.Contains(err.Error(), "index_vtt.m3u8") {
			t.Fatalf("want missing-rendition error, got %v", err)
		}
	})

	t.Run("subs: master lacks variant and rendition", func(t *testing.T) {
		dir := t.TempDir()
		// Master with no SUBTITLES line at all; no referenced vtt playlist.
		writeFile(t, dir, "master.m3u8", "#EXTM3U\n#EXT-X-VERSION:7\nindex.m3u8\n")
		writeFile(t, dir, "index.m3u8", "#EXTM3U\nseg_0000.m4s\n")
		gate := newReadiness(subCfg(dir), 7_000_000, "", nil)
		err := gate.Build()
		if err == nil || !strings.Contains(err.Error(), "SUBTITLES rendition") {
			t.Fatalf("want no-subtitle-rendition error, got %v", err)
		}
	})

	t.Run("subs: referenced vtt playlist is empty", func(t *testing.T) {
		dir := t.TempDir()
		writeSubbedOutput(t, dir, gateMasterNoVariant)
		writeFile(t, dir, "index_vtt.m3u8", "")
		gate := newReadiness(subCfg(dir), 7_000_000, "", nil)
		if err := gate.Build(); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("want empty-rendition error, got %v", err)
		}
	})
}

// Once the full output is present, Build succeeds and Publish makes the entry
// fetchable, serving the rewritten master (variant synthesized, subtitle
// defaulted/named, language set).
func TestReadinessPublishServesRewrittenMaster(t *testing.T) {
	dir := t.TempDir()
	writeSubbedOutput(t, dir, gateMasterNoVariant)
	gate := newReadiness(subCfg(dir), 7_000_000, "", nil)
	if err := gate.Build(); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if gate.IsReady() {
		t.Fatal("Build alone must not mark ready; Publish is the flip")
	}
	if err := gate.Publish(); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if !gate.IsReady() {
		t.Fatal("Publish must mark ready")
	}

	port, shutdown, err := StartServer(dir, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()
	served := getBody(t, fmt.Sprintf("http://127.0.0.1:%d/master.m3u8", port))
	for _, want := range []string{
		"#EXT-X-STREAM-INF:BANDWIDTH=7000000",
		"SUBTITLES=\"subs\"",
		"index.m3u8",
		"DEFAULT=YES",
		`NAME="English"`,
		`LANGUAGE="en"`,
		`URI="index_vtt.m3u8"`,
	} {
		if !strings.Contains(served, want) {
			t.Fatalf("served master missing %q:\n%s", want, served)
		}
	}
}

// An ffmpeg master that already has a variant keeps it; the rewrite only adds
// what is missing (no duplicate variant line).
func TestReadinessKeepsFfmpegVariantAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	writeSubbedOutput(t, dir, gateMasterWithVariant)
	gate := newReadiness(subCfg(dir), 7_000_000, "", nil)
	if err := gate.Build(); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := gate.Publish(); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	port, shutdown, _ := StartServer(dir, gate)
	defer shutdown()
	served := getBody(t, fmt.Sprintf("http://127.0.0.1:%d/master.m3u8", port))
	if strings.Count(served, "#EXT-X-STREAM-INF:") != 1 {
		t.Fatalf("exactly one variant line expected:\n%s", served)
	}
	if !strings.Contains(served, `CODECS="avc1.640028,mp4a.40.2"`) {
		t.Fatalf("ffmpeg's own variant attrs must be preserved:\n%s", served)
	}
}

// HDR attributes (CODECS, VIDEO-RANGE, FRAME-RATE) are computed once at Build
// from init.mp4 and the first segment and frozen into the served master.
func TestReadinessFreezesHDRAttributes(t *testing.T) {
	dir := t.TempDir()
	writeSubbedOutput(t, dir, gateMasterNoVariant)
	writeFile(t, dir, "init.mp4", "")
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), hdrInit(0, 24000, 0), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "seg_0000.m4s"),
		mediaSegment(traf(tfhd(1, 1001), trunDurations(1001, 1001))), 0o644); err != nil {
		t.Fatal(err)
	}
	gate := newReadiness(subCfg(dir), 7_000_000, "", nil)
	if err := gate.Build(); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := gate.Publish(); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	port, shutdown, _ := StartServer(dir, gate)
	defer shutdown()
	served := getBody(t, fmt.Sprintf("http://127.0.0.1:%d/master.m3u8", port))
	for _, want := range []string{
		`CODECS="hvc1.2.4.L150.B0,ec-3"`,
		"VIDEO-RANGE=PQ",
		"FRAME-RATE=23.976",
	} {
		if !strings.Contains(served, want) {
			t.Fatalf("frozen master missing %q:\n%s", want, served)
		}
	}
}

// The range hint reaches a frozen master when init.mp4 has no colr box.
func TestReadinessAppliesRangeHint(t *testing.T) {
	dir := t.TempDir()
	writeSubbedOutput(t, dir, gateMasterNoVariant)
	writeFile(t, dir, "init.mp4", string(initSegment(
		trak("vide", visualEntry("hvc1", hvcC(0, 0, 2, 0x20000000, constraintB0, 150))),
		trak("soun", audioEntry("ec-3", 0)),
	)))
	gate := newReadiness(subCfg(dir), 7_000_000, "PQ", nil)
	if err := gate.Build(); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := gate.Publish(); err != nil {
		t.Fatal(err)
	}
	port, shutdown, _ := StartServer(dir, gate)
	defer shutdown()
	if s := getBody(t, fmt.Sprintf("http://127.0.0.1:%d/master.m3u8", port)); !strings.Contains(s, "VIDEO-RANGE=PQ") {
		t.Fatalf("range hint not frozen into master:\n%s", s)
	}
}

// After publish, ffmpeg rewriting the on-disk master must not change a single
// byte of what the server returns: the freeze is the whole point.
func TestReadinessServedBodyImmutableAfterDiskChanges(t *testing.T) {
	dir := t.TempDir()
	writeSubbedOutput(t, dir, gateMasterNoVariant)
	gate := newReadiness(subCfg(dir), 7_000_000, "", nil)
	if err := gate.Build(); err != nil {
		t.Fatal(err)
	}
	if err := gate.Publish(); err != nil {
		t.Fatal(err)
	}
	port, shutdown, _ := StartServer(dir, gate)
	defer shutdown()
	url := fmt.Sprintf("http://127.0.0.1:%d/master.m3u8", port)
	first := getBody(t, url)

	// ffmpeg's trailer rewrites master.m3u8 on disk with a real variant line,
	// and (hypothetically) corrupts/empties it. The served bytes must not move.
	writeFile(t, dir, "master.m3u8", "#EXTM3U\nchanged-after-publish\n")
	writeFile(t, dir, "master.m3u8", "")
	for i := 0; i < 3; i++ {
		if got := getBody(t, url); got != first {
			t.Fatalf("served playlist changed between requests after publish:\nfirst:\n%s\ngot:\n%s", first, got)
		}
	}
}

// Concurrent requests after publish all return identical complete bytes — the
// user-visible guarantee that the playlist cannot differ between two fetches.
func TestReadinessConcurrentRequestsIdentical(t *testing.T) {
	dir := t.TempDir()
	writeSubbedOutput(t, dir, gateMasterNoVariant)
	gate := newReadiness(subCfg(dir), 7_000_000, "", nil)
	if err := gate.Build(); err != nil {
		t.Fatal(err)
	}
	if err := gate.Publish(); err != nil {
		t.Fatal(err)
	}
	port, shutdown, _ := StartServer(dir, gate)
	defer shutdown()
	url := fmt.Sprintf("http://127.0.0.1:%d/master.m3u8", port)

	var wg sync.WaitGroup
	results := make([]string, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := http.Get(url)
			if err != nil {
				t.Error(err)
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			results[i] = string(b)
		}(i)
	}
	wg.Wait()
	for _, s := range results[1:] {
		if s != results[0] || !strings.Contains(s, "#EXT-X-STREAM-INF:") {
			t.Fatalf("concurrent fetches diverged or incomplete:\n%q\nvs\n%q", results[0], s)
		}
	}
}

// Publish is atomic: only a fully-written staging file is renamed into place,
// and no staging file survives a completed publish or a failed one.
func TestReadinessAtomicPublishLeavesNoStaging(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "index.m3u8", "#EXTM3U\nseg_0000.m4s\n")
	gate := newReadiness(JobConfig{OutDir: dir}, 0, "", nil)
	if err := gate.Build(); err != nil {
		t.Fatal(err)
	}
	if err := gate.Publish(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.m3u8"+stagingSuffix)); !os.IsNotExist(err) {
		t.Fatal("staging file survived a successful publish")
	}

	// Publish without a Build must fail and create nothing.
	dir2 := t.TempDir()
	gate2 := newReadiness(JobConfig{OutDir: dir2}, 0, "", nil)
	if err := gate2.Publish(); err == nil {
		t.Fatal("Publish before Build must fail")
	}
	if entries, _ := os.ReadDir(dir2); len(entries) != 0 {
		t.Fatalf("failed Publish left files: %v", entries)
	}
}

// cleanOutDir sweeps a staging file left by a crash between write and rename.
func TestCleanOutDirSweepsStagingFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "master.m3u8"+stagingSuffix, "#EXTM3U\n")
	writeFile(t, dir, "index.m3u8", "#EXTM3U\n")
	cleanOutDir(dir)
	for _, f := range []string{"master.m3u8" + stagingSuffix, "index.m3u8"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Fatalf("%s survived the sweep", f)
		}
	}
}

// A no-subtitle cast's entry is the media playlist. It is hidden (404) until the
// gate opens, then served LIVE from disk so it can keep growing as ffmpeg
// appends segments — it must not be frozen, which would stall a long transcode
// at its first segments.
func TestReadinessNoSubsGatesThenServesLiveMediaPlaylist(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "index.m3u8", "#EXTM3U\n#EXT-X-TARGETDURATION:6\nseg_0000.m4s\n")
	c := JobConfig{OutDir: dir, VCodec: "h264", ACodec: "aac", AChannels: 2, VMap: 0, AMap: 1}
	gate := newReadiness(c, 0, "", nil)
	if gate.Entry() != "index.m3u8" {
		t.Fatalf("no-subs entry = %q, want index.m3u8", gate.Entry())
	}

	// Before readiness the entry 404s even though the file exists on disk.
	port, shutdown, _ := StartServer(dir, gate)
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/index.m3u8", port))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("entry before readiness: status %d, want 404", resp.StatusCode)
	}

	// EnsurePublished must NOT rename/freeze the media playlist.
	ready, err := gate.EnsurePublished()
	if err != nil || !ready {
		t.Fatalf("EnsurePublished: ready=%v err=%v", ready, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.m3u8"+stagingSuffix)); !os.IsNotExist(err) {
		t.Fatal("no-subs readiness must not create a staging file")
	}

	// After readiness the live, growing playlist is served from disk.
	url := fmt.Sprintf("http://127.0.0.1:%d/index.m3u8", port)
	first := "#EXTM3U\n#EXT-X-TARGETDURATION:6\nseg_0000.m4s\n"
	if got := getBody(t, url); got != first {
		t.Fatalf("no-subs entry not served live:\n%s", got)
	}
	// ffmpeg appends another segment; the next requests must reflect it (live).
	// Poll rather than fetch once, since the disk write and an HTTP read are
	// independent and need no ordering guarantee.
	want := first + "#EXTINF:6.0,\nseg_0001.m4s\n"
	_ = os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(want), 0o644)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got := getBody(t, url); strings.Contains(got, "seg_0001.m4s") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("live media playlist did not reflect appended segment")
		}
		time.Sleep(20 * time.Millisecond)
	}
	shutdown()
}

func TestPlaylistRefs(t *testing.T) {
	refs := playlistRefs(gateMasterNoVariant)
	want := map[string]bool{"index_vtt.m3u8": false}
	for _, r := range refs {
		if _, ok := want[r]; ok {
			want[r] = true
		}
	}
	for r, found := range want {
		if !found {
			t.Fatalf("playlistRefs did not find %q in %v", r, refs)
		}
	}
}

// The production race: the readiness poller and RunJob's progress=end callback
// both call EnsurePublished at once. The onReady transition (which carries the
// ready event) must fire exactly once, every caller must end ready, and the
// entry must hold a single coherent playlist with no staging file left over.
func TestEnsurePublishedConcurrentFiresOnReadyOnce(t *testing.T) {
	dir := t.TempDir()
	writeSubbedOutput(t, dir, gateMasterNoVariant)
	var fired atomic.Int32
	gate := newReadiness(subCfg(dir), 7_000_000, "", func() { fired.Add(1) })

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ready, err := gate.EnsurePublished()
			if err != nil {
				t.Errorf("EnsurePublished: %v", err)
				return
			}
			if !ready || !gate.IsReady() {
				t.Error("caller did not observe readiness")
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := fired.Load(); got != 1 {
		t.Fatalf("onReady fired %d times, want exactly 1", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "master.m3u8"+stagingSuffix)); !os.IsNotExist(err) {
		t.Fatal("staging file survived concurrent publish")
	}
	body, err := os.ReadFile(filepath.Join(dir, "master.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(body), "#EXT-X-STREAM-INF:") != 1 || !strings.Contains(string(body), "TYPE=SUBTITLES") {
		t.Fatalf("concurrent publish produced an incoherent playlist:\n%s", body)
	}
}

// EnsurePublished against an incomplete output reports "not ready" without an
// error and without firing onReady; a later complete output then succeeds.
func TestEnsurePublishedRetriesUntilComplete(t *testing.T) {
	dir := t.TempDir()
	var fired atomic.Int32
	gate := newReadiness(subCfg(dir), 7_000_000, "", func() { fired.Add(1) })

	// Only the master exists; the rendition playlist is still missing.
	writeFile(t, dir, "master.m3u8", gateMasterNoVariant)
	writeFile(t, dir, "index.m3u8", "#EXTM3U\nseg_0000.m4s\n")
	ready, err := gate.EnsurePublished()
	if err != nil {
		t.Fatalf("incomplete output is not an error: %v", err)
	}
	if ready || gate.IsReady() || fired.Load() != 0 {
		t.Fatal("incomplete output must not mark ready or fire onReady")
	}

	// Finish the output; the next attempt publishes and fires once.
	writeFile(t, dir, "index_vtt.m3u8", "#EXTM3U\nseg_0000.vtt\n")
	ready, err = gate.EnsurePublished()
	if err != nil || !ready || !gate.IsReady() {
		t.Fatalf("complete output must publish: ready=%v err=%v", ready, err)
	}
	if fired.Load() != 1 {
		t.Fatalf("onReady fired %d times, want 1", fired.Load())
	}
	// A subsequent call stays a no-op and does not re-fire.
	ready, err = gate.EnsurePublished()
	if err != nil || !ready || fired.Load() != 1 {
		t.Fatalf("repeat EnsurePublished must be a no-op, got ready=%v err=%v fired=%d", ready, err, fired.Load())
	}
}
