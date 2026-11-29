# Frame index unit tests

These tests exercise `FSTPSimpleVideoIndex` (the frame table used by the video
module) without a real FFmpeg installation. `mock/` provides a minimal,
scriptable FFmpeg ABI (fake demuxer with queued packets, controllable read
errors and a read barrier), and `mock_ffmpeg.cpp` implements it.

## Run

```sh
bash tools/index_test/run_index_tests.sh
```

## What is covered

1. **Not-ready queries** — before any build, `FindFrameByTime` returns `-1` and
   `GetFrameInfo` returns `false`; nothing masquerades as frame 0.
2. **Full packet scan** — every frame is present, frame numbers are contiguous,
   display times strictly increasing.
3. **Non-zero start timestamp** — exposed times are relative to the clip head
   (frame 0 at ~0 s); absolute PTS is still retained per entry.
4. **B-frame reordering** — packet (decode) order differs from display order;
   the published table is sorted by presentation time while file positions keep
   pointing at the original decode-order packets.
5. **Duplicate timestamps** — equal PTS stay in decode order (stable sort) and
   the normalised table is strictly increasing; time→frame round trips are
   stable.
6. **Truncated scan** — a non-EOF read error stops the scan early; the tail is
   extrapolated from the observed frame step so the table still covers the whole
   clip, remains monotonic, and never fabricates keyframes.
7. **Time→frame→time round trip** at the head, middle and tail, including
   mid-interval and out-of-range times.
8. **Reload / failure** — a failed open leaves no residue of the previous clip;
   the same object builds a different file cleanly; `Clear()` resets everything.
9. **Cancellation** — `CancelBuild()` during an in-flight scan makes it return
   `false` with the object clean and rebuildable.
10. **Concurrent reader vs. rebuild** — a reader that captures one snapshot per
    pass only ever observes complete, internally consistent tables.
11. **Keyframe / GOP statistics** computed from real keyframe marks.
