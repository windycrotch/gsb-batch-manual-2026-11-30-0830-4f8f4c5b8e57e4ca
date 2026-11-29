package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: airplay-helper serve|stop ...")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		runServe(os.Args[2:])
	case "stop":
		fs := flag.NewFlagSet("stop", flag.ExitOnError)
		out := fs.String("out", "", "output dir of the instance to stop")
		fs.Parse(os.Args[2:])
		if *out == "" {
			fmt.Fprintln(os.Stderr, "missing required flag: -out")
			os.Exit(2)
		}
		if err := TakeOver(filepath.Join(*out, "helper.pid")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		// The serving instance sweeps its own output on SIGTERM, and
		// TakeOver waited for it. This catches a helper that died without
		// sweeping (kill -9): after TakeOver nobody else owns the directory.
		cleanOutDir(*out)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}

func runServe(argv []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var c JobConfig
	var parent int
	var ipOverride, rangeHint string
	fs.StringVar(&c.Source, "source", "", "media file")
	fs.StringVar(&c.OutDir, "out", "", "HLS output dir")
	fs.StringVar(&c.FFmpeg, "ffmpeg", "", "ffmpeg binary")
	fs.IntVar(&parent, "parent", 0, "IINA pid to watch")
	fs.StringVar(&ipOverride, "ip", "", "LAN IPv4 address to advertise (auto-detected by default)")
	fs.Float64Var(&c.Duration, "duration", 0, "source duration seconds")
	fs.StringVar(&c.VCodec, "vcodec", "", "source video codec (mpv name)")
	fs.StringVar(&c.ACodec, "acodec", "", "source audio codec (mpv name)")
	fs.IntVar(&c.VDepth, "vdepth", 0, "source video bit depth (0 = unknown)")
	fs.IntVar(&c.VHeight, "vheight", 0, "source video height in pixels (0 = unknown)")
	fs.IntVar(&c.AChannels, "achannels", 2, "audio channel count")
	fs.IntVar(&c.VMap, "vmap", 0, "video stream ff-index")
	fs.IntVar(&c.AMap, "amap", 1, "audio stream ff-index")
	fs.StringVar(&c.SubMap, "smap", "", "embedded subtitle stream ff-index (empty = no subtitles)")
	fs.StringVar(&c.SubPath, "subpath", "", "external subtitle file (used as input 1; overrides -smap)")
	fs.StringVar(&c.SubLang, "sublang", "", "subtitle language tag for the HLS rendition")
	fs.StringVar(&c.SubName, "subname", "", "subtitle display name for the HLS rendition")
	fs.StringVar(&rangeHint, "vrange", "", "PQ or HLG when the player decodes an HDR transfer; used for the master's VIDEO-RANGE when init.mp4 has no colr box")
	fs.Parse(argv)

	// outOwned flips only once this process has won exclusive ownership of the
	// output directory. Only then may an exit sweep it: before that, the files
	// there may belong to another cast an instance is still serving.
	outOwned := false
	// releasePid is set once the pidfile is acquired; removing it is the last
	// step of every exit path. stopJob is replaced once ffmpeg is running.
	releasePid := func() {}
	stopJob := func() {}
	fail := func(msg string) {
		stopJob()
		if outOwned {
			cleanOutDir(c.OutDir)
		}
		releasePid()
		Emit(os.Stdout, "error", map[string]any{"msg": msg})
		os.Exit(1)
	}

	if c.Source == "" || c.OutDir == "" || c.FFmpeg == "" || parent == 0 {
		fail("missing required flags: -source, -out, -ffmpeg, -parent")
	}
	if _, err := os.Stat(c.FFmpeg); err != nil {
		fail("ffmpeg not found at " + c.FFmpeg + " — reinstall the plugin through IINA's plugin installer")
	}
	if err := os.MkdirAll(c.OutDir, 0o755); err != nil {
		fail(err.Error())
	}
	pidfile := filepath.Join(c.OutDir, "helper.pid")
	// Exclusive claim: a live owner means another cast is serving this
	// directory, so refuse without touching its files. A stale owner is
	// reaped inside AcquirePidfile.
	release, err := AcquirePidfile(pidfile)
	if err != nil {
		if errors.Is(err, ErrPidfileHeld) {
			fail("another cast is already serving this output directory")
		}
		fail(err.Error())
	}
	releasePid = release
	outOwned = true
	// We now own the directory outright; clear any leftovers from an instance
	// that died before its own sweep (kill -9).
	cleanOutDir(c.OutDir)

	var srcSize int64
	if fi, serr := os.Stat(c.Source); serr == nil {
		srcSize = fi.Size()
	}
	// readyURL is filled in once the server's port and LAN IP are known, which
	// is after the gate is constructed. The gate only fires onReady later, by
	// which point it is set, so the closure just reads the variable then.
	readyURL := ""
	// The ready event is emitted from inside the gate's one-shot readiness
	// transition, so it happens exactly once even though two goroutines (the
	// poller and RunJob's progress=end callback) race toward readiness.
	gate := newReadiness(c, AdvertisedBandwidth(c, srcSize), rangeHint, func() {
		Emit(os.Stdout, "ready", map[string]any{"url": readyURL})
	})
	port, shutdown, err := StartServer(c.OutDir, gate)
	if err != nil {
		fail(err.Error())
	}
	defer shutdown()

	ip, err := LanIP(ipOverride)
	if err != nil {
		fail(err.Error())
	}
	readyURL = fmt.Sprintf("http://%s:%d/%s", ip, port, gate.Entry())

	// publishReady validates that every playlist the TV needs is on disk and
	// complete, computes the final served bytes once, and atomically renames
	// them into place. The gate emits the ready event itself on that one
	// transition; this only reports whether readiness was reached. Returns
	// false while the output is still incomplete (the caller retries); an
	// actual IO failure fails the cast.
	publishReady := func() bool {
		ready, perr := gate.EnsurePublished()
		if perr != nil {
			fail(perr.Error())
		}
		return ready
	}

	var done <-chan error
	// publishReady is also handed to RunJob as the progress=end gate, so the
	// packaged event cannot be emitted until the playlist is published and the
	// ready event has gone out — even for a job that finishes instantly.
	stopJob, done = RunJob(c, os.Stdout, publishReady)

	// teardown is every non-error way out: stop ffmpeg (blocks until it has
	// exited), then sweep. The remux leaves with the cast, not at the next
	// one — a UHD remux is tens of gigabytes of temp (issue #12).
	teardown := func() {
		stopJob()
		cleanOutDir(c.OutDir)
		releasePid()
	}

	WatchParent(parent, func() {
		teardown()
		os.Exit(0)
	})
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)

	readyDeadline := time.Now().Add(120 * time.Second)
	readyTick := time.NewTicker(200 * time.Millisecond)
	defer readyTick.Stop()
	for {
		select {
		case <-readyTick.C:
			if gate.IsReady() {
				continue // already advertised; nothing left to poll for
			}
			if publishReady() {
				readyTick.Stop()
			} else if time.Now().After(readyDeadline) {
				fail("packaging produced no complete playlist within 120s")
			}
		case err := <-done:
			if err != nil {
				fail(err.Error())
			}
			if !publishReady() {
				fail("ffmpeg finished but produced no complete playlist")
			}
			// Keep serving completed VOD until killed.
			<-sigs
			teardown()
			Emit(os.Stdout, "stopped", nil)
			return
		case <-sigs:
			teardown()
			Emit(os.Stdout, "stopped", nil)
			return
		}
	}
}
