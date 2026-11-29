package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerMIMEAndRange(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte("#EXTM3U\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "seg_0000.m4s"), []byte("0123456789"), 0o644)
	gate := newReadiness(JobConfig{OutDir: dir}, 0, "", nil)

	port, shutdown, err := StartServer(dir, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()

	base := fmt.Sprintf("http://127.0.0.1:%d", port)

	// A segment (non-entry path) is still a plain file serve with its MIME.
	req, _ := http.NewRequest("GET", base+"/seg_0000.m4s", nil)
	req.Header.Set("Range", "bytes=2-4")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusPartialContent || string(body) != "234" {
		t.Fatalf("range request: status=%d body=%q", resp2.StatusCode, body)
	}
	if ct := resp2.Header.Get("Content-Type"); ct != "video/iso.segment" {
		t.Fatalf("m4s content-type = %q", ct)
	}
}

// The entry playlist must not be fetchable before the gate publishes it, even
// though ffmpeg has already created the file on disk.
func TestServerEntryHiddenBeforePublish(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte("#EXTM3U\n"), 0o644)
	gate := newReadiness(JobConfig{OutDir: dir}, 0, "", nil)

	port, shutdown, err := StartServer(dir, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/index.m3u8", port))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("entry before publish must 404, got %d", resp.StatusCode)
	}
}

// After publish the entry is served with the HLS MIME type and frozen bytes.
func TestServerServesPublishedEntry(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte("#EXTM3U\nseg_0000.m4s\n"), 0o644)
	c := JobConfig{OutDir: dir}
	gate := newReadiness(c, 0, "", nil)
	if err := gate.Build(); err != nil {
		t.Fatal(err)
	}
	if err := gate.Publish(); err != nil {
		t.Fatal(err)
	}

	port, shutdown, err := StartServer(dir, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/index.m3u8", port))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("published entry: status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
		t.Fatalf("m3u8 content-type = %q", ct)
	}
	if string(body) != "#EXTM3U\nseg_0000.m4s\n" {
		t.Fatalf("served entry not the frozen bytes:\n%s", body)
	}
}

// A request for the master when this cast has no subtitles is a plain file
// request, not a gate entry: the gate only owns the configured entry name.
func TestServerGateOnlyOwnsEntry(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "master.m3u8"), []byte("#EXTM3U\n"), 0o644)
	// No-subs config: entry is index.m3u8, which does not exist.
	gate := newReadiness(JobConfig{OutDir: dir}, 0, "", nil)

	port, shutdown, err := StartServer(dir, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/master.m3u8", port))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("non-entry master should fall through to file serve, got %d", resp.StatusCode)
	}
}

func TestServerVttMIME(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "seg_0000.vtt"), []byte("WEBVTT\n"), 0o644)
	gate := newReadiness(JobConfig{OutDir: dir}, 0, "", nil)
	port, shutdown, err := StartServer(dir, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/seg_0000.vtt", port))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/vtt") {
		t.Fatalf("vtt content-type = %q", ct)
	}
}

func getBody(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
