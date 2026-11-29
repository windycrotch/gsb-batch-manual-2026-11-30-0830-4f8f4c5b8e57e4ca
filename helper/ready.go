package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// stagingSuffix marks the hidden, in-progress publish of a playlist. A file
// under this name is never referenced by anything the TV can fetch, and
// cleanOutDir sweeps it on every exit path, so a crash mid-publish leaves no
// visible half-written playlist behind.
const stagingSuffix = ".ready.tmp"

// readiness is the gate between "ffmpeg is writing files" and "the TV may be
// told the stream exists".
//
// The subtitled entry (master.m3u8) is rewritten by the helper (variant line,
// CODECS/VIDEO-RANGE/FRAME-RATE, subtitle labeling) from files ffmpeg keeps
// mutating until its trailer, so it is computed once and frozen into immutable
// bytes (entryBody): the served master can never differ between two requests.
// The no-subtitle entry is the media playlist (index.m3u8), which the helper
// does not rewrite and which legitimately grows as ffmpeg appends segments —
// freezing it would stall a long transcode at its first segments. For that
// shape readiness only gates *availability* (the entry 404s until it exists
// and is valid), after which it is served live from disk; entryBody stays nil.
// In both shapes no ready event is emitted and the entry is not fetchable
// until every playlist it references is on disk and complete.
//
// All other files (segments, init.mp4, the raw ffmpeg playlists) are served
// straight from disk by the surrounding FileServer.
type readiness struct {
	dir       string
	cfg       JobConfig
	bandwidth int
	rangeHint string
	entry     string // advertised playlist: master.m3u8 with subs, index.m3u8 without
	// onReady runs exactly once, inside the lock, on the transition to ready.
	// It carries the ready event out to the serve loop, so the event can never
	// be emitted twice even when two goroutines reach readiness concurrently.
	onReady func()

	mu        sync.RWMutex
	ready     bool
	entryBody []byte // frozen master bytes (subtitled casts); nil for the live no-subs media playlist
	// warnedFrameRate preserves the old server's one-shot diagnostic: an HDR
	// variant without FRAME-RATE is rejected by AVFoundation, so say why once.
	warnedFrameRate bool
}

func newReadiness(c JobConfig, bandwidth int, rangeHint string, onReady func()) *readiness {
	return &readiness{
		dir:       c.OutDir,
		cfg:       c,
		bandwidth: bandwidth,
		rangeHint: rangeHint,
		entry:     c.PlaylistName(),
		onReady:   onReady,
	}
}

// Entry is the playlist file name the TV is handed.
func (r *readiness) Entry() string { return r.entry }

// IsReady reports whether Publish has completed and the advertised playlist is
// safe to hand out.
func (r *readiness) IsReady() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ready
}

// EnsurePublished is the single production entry point to readiness. It
// validates that the entry and every playlist it references are complete, then
// opens the gate — all under one write lock, so concurrent callers (the
// readiness poller and RunJob's progress=end callback) serialize: the first to
// find a complete output performs the transition, every later caller is a
// no-op. For subtitled casts it also atomically publishes the frozen rewritten
// master; for no-subtitle casts it leaves ffmpeg's media playlist on disk to be
// served live. Returns true once ready, false while the output is still
// incomplete (changing nothing visible in that case).
func (r *readiness) EnsurePublished() (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ready {
		return true, nil
	}
	body, err := r.computeBody()
	if err != nil {
		return false, nil // not ready yet; not an error worth failing the cast
	}
	if r.cfg.HasSub() {
		// Only the rewritten master is frozen and atomically renamed into
		// place; the media playlist must keep growing as a live playlist.
		if err := r.publishLocked(body); err != nil {
			return false, err // an actual IO failure: caller fails the cast
		}
		// A non-nil entryBody is what makes the Handler serve frozen bytes;
		// the no-subs media playlist deliberately leaves it nil for live
		// serving through the FileServer.
		r.entryBody = body
	}
	r.markReadyLocked()
	return true, nil
}

// computeBody reads and validates the entry and every playlist it references,
// returning the exact frozen bytes to serve. It performs no writes. Caller
// must hold r.mu (it mutates entryBody).
func (r *readiness) computeBody() ([]byte, error) {
	entryPath := filepath.Join(r.dir, r.entry)
	raw, err := os.ReadFile(entryPath)
	if err != nil {
		return nil, fmt.Errorf("advertised playlist %s not on disk yet: %w", r.entry, err)
	}
	if err := validatePlaylist(r.entry, raw); err != nil {
		return nil, err
	}

	body := raw
	if r.cfg.HasSub() {
		// The entry is ffmpeg's master: apply the same rewrite the server used
		// to do per request, once, so every response is identical.
		v := VariantAttrs(r.dir, r.rangeHint)
		if v.VideoRange != "" && v.FrameRate == "" && !r.warnedFrameRate {
			// The TV will reject this master; say why in the plugin log.
			r.warnedFrameRate = true
			fmt.Fprintf(os.Stderr, "HDR variant (%s) has no FRAME-RATE: could not read the frame rate from %s\n", v.VideoRange, firstSegment)
		}
		body = []byte(AddVariantAttrs(
			EnsureVariant(RewriteMasterPlaylist(string(raw), r.cfg.SubName, r.cfg.SubLang), r.bandwidth),
			v))
		if err := validateServedMaster(body); err != nil {
			return nil, err
		}
	}

	// Every playlist referenced by the entry (the media playlist, and with
	// subtitles the WebVTT rendition) must exist and be complete, or the TV
	// would 404 / spin on a playlist advertised too early.
	if err := validateReferences(r.dir, r.entry, body, r.cfg.HasSub()); err != nil {
		return nil, err
	}
	return body, nil
}

// Build computes the exact playlist bytes the TV will receive and verifies
// every playlist it depends on is already on disk and complete, without
// publishing. It changes nothing visible and writes nothing to the output
// directory, so a failed build leaves no artifacts behind. Exposed for direct
// unit testing; production code uses EnsurePublished.
func (r *readiness) Build() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	body, err := r.computeBody()
	if err != nil {
		return err
	}
	r.entryBody = body
	return nil
}

// validateReferences stat-and-validates every .m3u8 the served entry points
// at. body is the frozen entry (rewritten master for subtitled casts, ffmpeg's
// media playlist otherwise).
func validateReferences(dir, entry string, body []byte, hasSub bool) error {
	seen := map[string]bool{}
	for _, ref := range playlistRefs(string(body)) {
		if seen[ref] || !strings.HasSuffix(ref, ".m3u8") {
			continue // segments (.m4s/.vtt) arrive progressively; only playlists gate readiness
		}
		seen[ref] = true
		b, err := os.ReadFile(filepath.Join(dir, ref))
		if err != nil {
			return fmt.Errorf("playlist %s references %s which is not on disk yet: %w", entry, ref, err)
		}
		if err := validatePlaylist(ref, b); err != nil {
			return err
		}
	}
	if hasSub && !seen["index_vtt.m3u8"] {
		// A master without a subtitle rendition reproduces the "no subtitles in
		// the TV's menu" failure even when all files exist.
		return fmt.Errorf("master playlist has no subtitle rendition pointing at index_vtt.m3u8")
	}
	return nil
}

// validateServedMaster checks the rewritten, frozen master carries what
// AVFoundation needs: a variant line (issue #26) and a subtitle rendition.
func validateServedMaster(master []byte) error {
	s := string(master)
	if !strings.Contains(s, "#EXT-X-STREAM-INF:") {
		return fmt.Errorf("served master has no #EXT-X-STREAM-INF variant line")
	}
	if !strings.Contains(s, "TYPE=SUBTITLES") {
		return fmt.Errorf("served master has no SUBTITLES rendition")
	}
	return validatePlaylist("master.m3u8", master)
}

// validatePlaylist rejects an empty or headerless m3u8 — the shape of a file
// caught while ffmpeg is still creating it.
func validatePlaylist(name string, b []byte) error {
	if len(bytes.TrimSpace(b)) == 0 {
		return fmt.Errorf("%s is empty", name)
	}
	if !bytes.HasPrefix(bytes.TrimSpace(b), []byte("#EXTM3U")) {
		return fmt.Errorf("%s is missing its #EXTM3U header", name)
	}
	return nil
}

// playlistRefs returns every URI a playlist names: plain URI lines (variant
// and media segments) and URI="..." attributes of EXT-X-MEDIA renditions.
func playlistRefs(content string) []string {
	var refs []string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		refs = append(refs, line)
	}
	const marker = `URI="`
	for _, line := range strings.Split(content, "\n") {
		i := strings.Index(line, marker)
		if i < 0 {
			continue
		}
		rest := line[i+len(marker):]
		if j := strings.Index(rest, `"`); j >= 0 {
			refs = append(refs, rest[:j])
		}
	}
	return refs
}

// Publish freezes the playlist Build computed into the entry file, atomically:
// the bytes land in a hidden staging file and are renamed into place, so a
// concurrent reader can never observe a partial playlist. The rename is the
// single moment the entry becomes usable, and it is also the readiness flip —
// before it returns IsReady is false and the HTTP handler 404s the entry.
// Exposed for direct unit testing; production code uses EnsurePublished.
func (r *readiness) Publish() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entryBody == nil {
		return fmt.Errorf("cannot publish before a successful Build")
	}
	if err := r.publishLocked(r.entryBody); err != nil {
		return err
	}
	r.markReadyLocked()
	return nil
}

// markReadyLocked flips readiness and fires the one-shot onReady callback. The
// ready bool is checked under the same lock, so the callback — and therefore
// the ready event — runs at most once. Caller must hold r.mu.
func (r *readiness) markReadyLocked() {
	if r.ready {
		return
	}
	r.ready = true
	if r.onReady != nil {
		r.onReady()
	}
}

// publishLocked writes body to a hidden staging file and atomically renames it
// over the entry. Caller must hold r.mu, which serializes the two goroutines
// that can reach readiness so they never touch the same staging path at once.
func (r *readiness) publishLocked(body []byte) error {
	final := filepath.Join(r.dir, r.entry)
	staging := final + stagingSuffix
	return atomicWriteFile(staging, final, body)
}

// atomicWriteFile writes data to staging then renames it over final. On the
// same directory rename is atomic, so final either holds the previous complete
// content or the new complete content — never a mix. A failed write removes
// the staging file.
func atomicWriteFile(staging, final string, data []byte) error {
	if err := os.WriteFile(staging, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(staging, final); err != nil {
		os.Remove(staging)
		return err
	}
	return nil
}

// Handler serves the advertised entry playlist once ready. A request for the
// entry before the gate opens is answered 404 even though ffmpeg has already
// created the file on disk: it is not a usable playlist until the helper has
// verified it and its references. After readiness:
//   - subtitled casts serve the frozen master (entryBody), so every response
//     is byte-identical regardless of what ffmpeg is doing on disk;
//   - no-subtitle casts return false to let the FileServer serve the live,
//     still-growing media playlist (freezing it would stall a long transcode).
//
// Non-entry requests always return false for plain file serving.
func (r *readiness) Handler(w http.ResponseWriter, req *http.Request) bool {
	if req.URL.Path != "/"+r.entry {
		return false
	}
	r.mu.RLock()
	ready := r.ready
	body := r.entryBody
	r.mu.RUnlock()
	if !ready {
		http.NotFound(w, req)
		return true
	}
	if body == nil {
		// No-subtitle media playlist: serve it live from disk.
		return false
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Write(body)
	return true
}
