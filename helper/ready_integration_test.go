package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// event is one parsed line of helper stdout.
type helperEvent struct {
	event string
	url   string
	raw   map[string]any
}

func parseEvents(t *testing.T, r io.Reader) []helperEvent {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	var out []helperEvent
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad event line %q: %v", line, err)
		}
		ev := helperEvent{event: m["event"].(string), raw: m}
		if u, ok := m["url"].(string); ok {
			ev.url = u
		}
		out = append(out, ev)
	}
	return out
}

func hasEvent(evs []helperEvent, name string) bool {
	for _, e := range evs {
		if e.event == name {
			return true
		}
	}
	return false
}

// serveArgs builds the standard serve flags for a stub-driven helper.
func serveArgs(bin, source, out, stub string, parent int, subs bool) []string {
	args := []string{bin, "serve",
		"-source", source, "-out", out, "-ffmpeg", stub,
		"-parent", strconv.Itoa(parent), "-duration", "60",
		"-vcodec", "h264", "-acodec", "aac", "-achannels", "2", "-vmap", "0", "-amap", "1"}
	if subs {
		args = append(args, "-smap", "2", "-sublang", "en", "-subname", "English")
	}
	return args
}

// A no-subs stub that writes a complete media playlist, optionally continues
// to idle, and can append to the playlist while running.
func noSubStub(t *testing.T, out, tail string) string {
	t.Helper()
	stub := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\n" +
		"echo '#EXTM3U' > " + out + "/index.m3u8\n" +
		"echo 'init' > " + out + "/init.mp4\n" +
		"echo 'seg' > " + out + "/seg_0000.m4s\n" +
		"echo out_time_us=1000000\n" +
		tail + "\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return stub
}

// A subs stub that writes all three required playlists (master starts without
// a variant, like a real in-progress hlsenc), then runs tail.
func subStub(t *testing.T, out, tail string) string {
	t.Helper()
	stub := filepath.Join(t.TempDir(), "ffmpeg")
	master := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="subtitle_0",DEFAULT=NO,AUTOSELECT=YES,URI="index_vtt.m3u8"
`
	script := "#!/bin/sh\n" +
		"echo '#EXTM3U' > " + out + "/index.m3u8\n" +
		"echo '#EXTM3U' > " + out + "/index_vtt.m3u8\n" +
		"echo 'WEBVTT' > " + out + "/seg_0000.vtt\n" +
		"cat > " + out + "/master.m3u8 <<'EOF'\n" + master + "EOF\n" +
		"echo out_time_us=1000000\n" +
		tail + "\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return stub
}

// Issue: ready used to be able to fire while the entry playlist still lacked
// its variant line or the subtitle rendition did not exist yet. Here the stub
// initially writes a master with no variant AND delays the VTT playlist; the
// helper must not emit ready until both are present and complete.
func TestReadyWaitsForCompleteSubtitledPlaylists(t *testing.T) {
	bin := buildHelper(t)
	out := t.TempDir()
	stub := filepath.Join(t.TempDir(), "ffmpeg")
	// Phase 1: master + media playlist only, no vtt rendition. After 1s
	// finish the output, then idle like a long transcode.
	script := "#!/bin/sh\n" +
		"cat > " + out + "/master.m3u8 <<'EOF'\n" + gateMasterNoVariant + "EOF\n" +
		"echo '#EXTM3U' > " + out + "/index.m3u8\n" +
		"sleep 1\n" +
		"echo '#EXTM3U' > " + out + "/index_vtt.m3u8\n" +
		"echo 'WEBVTT' > " + out + "/seg_0000.vtt\n" +
		"echo out_time_us=1000000\n" +
		"trap 'exit 0' TERM\nsleep 60\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(serveArgs(bin, "/dev/null", out, stub, os.Getpid(), true)[0],
		serveArgs(bin, "/dev/null", out, stub, os.Getpid(), true)[1:]...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	url := waitReady(t, stdout, 15*time.Second)
	if !strings.HasSuffix(url, "/master.m3u8") {
		t.Fatalf("subtitled ready url must be master.m3u8, got %q", url)
	}

	// The advertised master must already carry a variant line and the
	// subtitle rendition; the rendition playlist must be fetchable.
	master := getBody(t, url)
	if !strings.Contains(master, "#EXT-X-STREAM-INF:") {
		t.Fatalf("ready master has no variant line:\n%s", master)
	}
	if !strings.Contains(master, "TYPE=SUBTITLES") || !strings.Contains(master, `NAME="English"`) {
		t.Fatalf("ready master lacks the labeled subtitle rendition:\n%s", master)
	}
	vttURL := strings.Replace(url, "master.m3u8", "index_vtt.m3u8", 1)
	resp, err := http.Get(vttURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("subtitle rendition not fetchable at ready: %d", resp.StatusCode)
	}
}

// Once ready is announced, the served MASTER (the subtitled entry) must not
// change between two requests even though ffmpeg is still running and rewriting
// its own master.m3u8 on disk. This is the exact issue-#26 shape the freeze
// exists for: a later per-request read would otherwise see different content.
func TestServedMasterStableAfterReadyWhileFFmpegRuns(t *testing.T) {
	bin := buildHelper(t)
	out := t.TempDir()
	stub := filepath.Join(t.TempDir(), "ffmpeg")
	// Lay down a complete subtitled output, then keep rewriting master.m3u8 on
	// disk (as hlsenc does at its trailer) every 100ms until terminated.
	script := "#!/bin/sh\n" +
		"cat > " + out + "/master.m3u8 <<'EOF'\n" + gateMasterNoVariant + "EOF\n" +
		"echo '#EXTM3U' > " + out + "/index.m3u8\n" +
		"echo '#EXTM3U' > " + out + "/index_vtt.m3u8\n" +
		"echo 'WEBVTT' > " + out + "/seg_0000.vtt\n" +
		"echo out_time_us=1000000\n" +
		"trap 'exit 0' TERM\n" +
		// Keep master.m3u8 a VALID, complete playlist while changing it, so the
		// gate can open; the point is that even valid on-disk rewrites after
		// readiness must not reach the TV, which serves the frozen copy.
		"i=0; while [ $i -lt 50 ]; do { cat <<EOF\n#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"subtitle_0\",DEFAULT=YES,AUTOSELECT=YES,URI=\"index_vtt.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=$i,SUBTITLES=\"subs\"\nindex.m3u8\nEOF\n} > " + out + "/master.m3u8; i=$((i+1)); sleep 0.1; done\n" +
		"sleep 60\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(serveArgs(bin, "/dev/null", out, stub, os.Getpid(), true)[0],
		serveArgs(bin, "/dev/null", out, stub, os.Getpid(), true)[1:]...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	url := waitReady(t, stdout, 15*time.Second)
	if !strings.HasSuffix(url, "/master.m3u8") {
		t.Fatalf("subtitled entry must be master.m3u8, got %q", url)
	}
	first := getBody(t, url)
	if !strings.Contains(first, "#EXT-X-STREAM-INF:") || !strings.Contains(first, `NAME="English"`) {
		t.Fatalf("frozen master incomplete at ready:\n%s", first)
	}
	time.Sleep(500 * time.Millisecond) // let the stub rewrite the on-disk master several times
	for i := 0; i < 3; i++ {
		if got := getBody(t, url); got != first {
			t.Fatalf("served master changed after ready:\nfirst:\n%s\ngot:\n%s", first, got)
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// A second serve instance against a directory another live helper is serving
// must be refused with an error event, must not sweep the first cast's files,
// and only the first instance may have announced ready.
func TestSecondInstanceDoesNotClobberLiveCast(t *testing.T) {
	bin := buildHelper(t)
	out := t.TempDir()
	stub := noSubStub(t, out, "trap 'exit 0' TERM\nsleep 60")

	first := exec.Command(bin, "serve",
		"-source", "/dev/null", "-out", out, "-ffmpeg", stub,
		"-parent", fmt.Sprint(os.Getpid()), "-duration", "60",
		"-vcodec", "h264", "-acodec", "aac", "-achannels", "2", "-vmap", "0", "-amap", "1")
	firstOut, _ := first.StdoutPipe()
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.Process.Kill(); first.Wait() })
	firstURL := waitReady(t, firstOut, 15*time.Second)

	// Second instance points at the SAME output directory with its own stub.
	stub2Dir := t.TempDir()
	stub2 := filepath.Join(stub2Dir, "ffmpeg")
	os.WriteFile(stub2, []byte("#!/bin/sh\necho SHOULD-NEVER-RUN\nexit 1\n"), 0o755)
	second := exec.Command(bin, "serve",
		"-source", "/dev/null", "-out", out, "-ffmpeg", stub2,
		"-parent", fmt.Sprint(os.Getpid()), "-duration", "60",
		"-vcodec", "h264", "-acodec", "aac", "-achannels", "2", "-vmap", "0", "-amap", "1")
	pipe, _ := second.StdoutPipe()
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	evs := parseEvents(t, pipe)
	waitExit(t, second, 10*time.Second)

	if !hasEvent(evs, "error") {
		t.Fatalf("second instance must emit error, got %v", evs)
	}
	if hasEvent(evs, "ready") {
		t.Fatal("second instance must never announce ready over a live cast's directory")
	}

	// The first cast's files and server are untouched.
	for _, f := range castFiles {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Fatalf("first cast's %s was removed by the refused instance", f)
		}
	}
	if resp, err := http.Get(firstURL); err != nil || resp.StatusCode != 200 {
		t.Fatalf("first cast no longer serving after the refused instance: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
}

// packaged may only be reported for a job that actually completed; more
// importantly the user-facing ordering guarantee is that ready precedes it and
// the advertised playlist is stable across the boundary.
func TestPackagedBoundaryKeepsPlaylistStable(t *testing.T) {
	bin := buildHelper(t)
	out := t.TempDir()
	// Lays down the full output, emits the ffmpeg progress-end line and exits
	// (a completed VOD), so the helper reports packaged and keeps serving.
	stub := noSubStub(t, out, "echo progress=end\nexit 0")

	cmd := exec.Command(bin, "serve",
		"-source", "/dev/null", "-out", out, "-ffmpeg", stub,
		"-parent", fmt.Sprint(os.Getpid()), "-duration", "60",
		"-vcodec", "h264", "-acodec", "aac", "-achannels", "2", "-vmap", "0", "-amap", "1")
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	sc := bufio.NewScanner(stdout)
	var url string
	order := []string{}
	sawReady, sawPackaged := false, false
	deadline := time.After(15 * time.Second)
	for !(sawReady && sawPackaged) {
		lineCh := make(chan string, 1)
		go func() {
			if sc.Scan() {
				lineCh <- sc.Text()
			} else {
				lineCh <- ""
			}
		}()
		select {
		case line := <-lineCh:
			if line == "" {
				t.Fatal("stdout closed before packaged")
			}
			var m map[string]any
			json.Unmarshal([]byte(line), &m)
			switch m["event"] {
			case "ready":
				sawReady = true
				order = append(order, "ready")
				url, _ = m["url"].(string)
			case "packaged":
				sawPackaged = true
				order = append(order, "packaged")
			case "error":
				t.Fatalf("helper errored: %v", m)
			}
		case <-deadline:
			t.Fatalf("timeout ready=%v packaged=%v", sawReady, sawPackaged)
		}
	}
	if !sawReady {
		t.Fatal("packaged arrived without a preceding ready")
	}
	// ready must be the first of the two: the TV may never be told the stream
	// exists after the "100% packaged" signal has already gone out.
	if len(order) < 2 || order[0] != "ready" || order[len(order)-1] != "packaged" {
		t.Fatalf("event order = %v, want ready before packaged", order)
	}
	// After the job exited, the VOD playlist is still served and unchanged.
	first := getBody(t, url)
	if got := getBody(t, url); got != first {
		t.Fatal("playlist changed across the packaged boundary")
	}
}

// A packaging failure must sweep every artifact and emit error, never ready.
func TestFailedPackagingSweepsAndNeverReady(t *testing.T) {
	bin := buildHelper(t)
	out := t.TempDir()
	// Writes partial output then fails.
	stub := filepath.Join(t.TempDir(), "ffmpeg")
	os.WriteFile(stub, []byte(fmt.Sprintf(
		"#!/bin/sh\necho '#EXTM3U' > %s/index.m3u8\necho seg > %s/seg_0000.m4s\necho 'boom' >&2\nexit 1\n",
		out, out)), 0o755)

	cmd := exec.Command(bin, "serve",
		"-source", "/dev/null", "-out", out, "-ffmpeg", stub,
		"-parent", fmt.Sprint(os.Getpid()), "-duration", "60",
		"-vcodec", "h264", "-acodec", "aac", "-achannels", "2", "-vmap", "0", "-amap", "1")
	pipe, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	evs := parseEvents(t, pipe)
	waitExit(t, cmd, 10*time.Second)

	if hasEvent(evs, "ready") {
		t.Fatal("a failed cast must never announce ready")
	}
	if !hasEvent(evs, "error") {
		t.Fatalf("expected error event, got %v", evs)
	}
	assertSwept(t, out)
}

// Stopping via the `stop` subcommand leaves a directory with no artifacts and
// no pidfile, and a subsequent cast into the same directory works end to end.
func TestStopThenRecastIntoSameDirectory(t *testing.T) {
	bin := buildHelper(t)
	out := t.TempDir()

	stub := noSubStub(t, out, "trap 'exit 0' TERM\nsleep 60")
	first := exec.Command(bin, "serve",
		"-source", "/dev/null", "-out", out, "-ffmpeg", stub,
		"-parent", fmt.Sprint(os.Getpid()), "-duration", "60",
		"-vcodec", "h264", "-acodec", "aac", "-achannels", "2", "-vmap", "0", "-amap", "1")
	firstOut, _ := first.StdoutPipe()
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	waitReady(t, firstOut, 15*time.Second)

	if err := exec.Command(bin, "stop", "-out", out).Run(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitExit(t, first, 5*time.Second)
	assertSwept(t, out)

	// Recast: a fresh stub (the old file is fine to reuse) must acquire the
	// now-free directory and reach ready.
	stub2 := noSubStub(t, out, "trap 'exit 0' TERM\nsleep 60")
	second := exec.Command(bin, "serve",
		"-source", "/dev/null", "-out", out, "-ffmpeg", stub2,
		"-parent", fmt.Sprint(os.Getpid()), "-duration", "60",
		"-vcodec", "h264", "-acodec", "aac", "-achannels", "2", "-vmap", "0", "-amap", "1")
	secondOut, _ := second.StdoutPipe()
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { second.Process.Kill(); second.Wait() })
	url := waitReady(t, secondOut, 15*time.Second)
	if resp, err := http.Get(url); err != nil || resp.StatusCode != 200 {
		t.Fatalf("recast did not serve a ready playlist: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
}

// Parent-process exit must sweep the directory (watchdog path).
func TestParentDeathIntegrationSweeps(t *testing.T) {
	bin := buildHelper(t)
	out := t.TempDir()
	parent := exec.Command("/bin/sleep", "60")
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { parent.Process.Kill(); parent.Wait() })
	stub := noSubStub(t, out, "trap 'exit 0' TERM\nsleep 60")
	cmd := exec.Command(serveArgs(bin, "/dev/null", out, stub, parent.Process.Pid, false)[0],
		serveArgs(bin, "/dev/null", out, stub, parent.Process.Pid, false)[1:]...)
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitReady(t, stdout, 15*time.Second)

	parent.Process.Kill()
	parent.Wait()
	waitExit(t, cmd, 10*time.Second) // watchdog polls every 2s
	assertSwept(t, out)
}

// In production a single gate is built and published once by the serve loop,
// then read concurrently by HTTP handlers. This mirrors that: the publish
// happens first, then many goroutines read the frozen state through the
// handler's lock without observing a partial or changing result.
func TestConcurrentGateReadsAfterPublish(t *testing.T) {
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
	errs := make(chan error, 16)
	bodies := make(chan string, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(url)
			if err != nil {
				errs <- err
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				errs <- fmt.Errorf("status %d", resp.StatusCode)
				return
			}
			bodies <- string(b)
		}()
	}
	wg.Wait()
	close(errs)
	close(bodies)
	for err := range errs {
		t.Fatal(err)
	}
	var first string
	for b := range bodies {
		if first == "" {
			first = b
		} else if b != first {
			t.Fatal("concurrent readers saw different playlist bytes")
		}
	}
	if !strings.Contains(first, "#EXT-X-STREAM-INF:") {
		t.Fatalf("served body incomplete:\n%s", first)
	}
}

// A second Build+Publish on the same gate is harmless and idempotent: it
// re-freezes an equivalent playlist and never leaves a staging file behind.
func TestRebuildAndRepublishIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	writeSubbedOutput(t, dir, gateMasterNoVariant)
	gate := newReadiness(subCfg(dir), 7_000_000, "", nil)
	if err := gate.Build(); err != nil {
		t.Fatal(err)
	}
	if err := gate.Publish(); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(filepath.Join(dir, "master.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.Build(); err != nil {
		t.Fatal(err)
	}
	if err := gate.Publish(); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(filepath.Join(dir, "master.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatal("republishing changed the frozen playlist")
	}
	if _, err := os.Stat(filepath.Join(dir, "master.m3u8"+stagingSuffix)); !os.IsNotExist(err) {
		t.Fatal("staging file left behind by republish")
	}
}
