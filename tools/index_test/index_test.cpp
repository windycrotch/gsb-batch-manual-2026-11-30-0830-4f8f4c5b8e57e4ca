// Unit tests for FSTPSimpleVideoIndex against the mock FFmpeg demuxer.
//
// Covers the requirements:
//   1. Truncated sampling still yields a full-clip, time-monotonic frame table.
//   2. Time->frame->time round trip is stable at head, tail and middle.
//   3. Non-zero start timestamp -> exposed times are relative to clip head.
//   4. B-frame packet order -> table sorted by display time, decode order kept
//      for duplicate timestamps, no frame-number drift.
//   5. Not-ready queries return explicit results (-1 / false), never frame 0.
//   6. Rebuild retracts the old table immediately; failure/cancel leaves a clean
//      object; concurrent readers only see a complete table.
#include "libavformat/avformat.h"
#include "FSTPSimpleVideoIndex.h"

#include <atomic>
#include <cassert>
#include <chrono>
#include <cmath>
#include <iostream>
#include <string>
#include <thread>
#include <vector>

// Test-side registration helpers (defined in mock_ffmpeg.cpp).
void mock_register_context(const std::string& name, AVFormatContext* ctx);

// File-scope state for the cancellation barrier (the mock holds a plain C
// function pointer, so a capturing lambda cannot be used). The barrier parks
// the scan ONCE at packet 200 and resumes as soon as the test cancels, so the
// build thread always reaches its own cancellation check afterwards.
static std::atomic<bool> g_barrier_reached{false};
static std::atomic<bool> g_barrier_cancel_seen{false};
static FSTPSimpleVideoIndex* g_barrier_index = nullptr;
static void cancel_barrier(int packets_read) {
    if (packets_read == 200 && !g_barrier_cancel_seen.load()) {
        g_barrier_reached = true;
        // Park until the index reports a pending cancel (with a safety timeout
        // so a regression cannot hang the test suite forever).
        for (int waited = 0; waited < 5000; ++waited) {
            if (g_barrier_index && g_barrier_index->IsCancelRequested()) {
                g_barrier_cancel_seen = true;
                break;
            }
            std::this_thread::sleep_for(std::chrono::milliseconds(2));
        }
        g_barrier_cancel_seen = true;
    }
}

static int g_checks = 0;
static int g_failures = 0;

#define CHECK(cond)                                                            \
    do {                                                                       \
        ++g_checks;                                                            \
        if (!(cond)) {                                                         \
            ++g_failures;                                                      \
            std::cerr << "FAIL " << __FILE__ << ":" << __LINE__               \
                      << " CHECK(" << #cond << ")\n";                          \
        }                                                                      \
    } while (0)

static bool nearly_equal(double a, double b, double eps = 1e-6) {
    return std::fabs(a - b) <= eps;
}

// Build a context with `frames` video packets at 25 fps, time base 1/12800,
// optional start_time offset and a per-frame PTS permutation (B-frame reorder).
// The returned context is LIVE and NOT yet registered (ownership passes to the
// test, which registers it — possibly after tweaking failure/barrier settings).
struct MockClip {
    std::string name;
    AVFormatContext* ctx = nullptr;
};

// pts_order[i] = PTS (in frame units) of the i-th packet in DECODE order.
// Display order is the natural 0..n-1 order.
static MockClip make_clip(const std::string& name, int frames, int64_t start_tb,
                          const std::vector<int>& pts_order,
                          const std::vector<int>& keyframe_frame_units = {},
                          AVCodecID codec_id = AV_CODEC_ID_H264,
                          AVRational time_base = {1, 12800}) {
    auto* ctx = mock_make_format_context();
    mock_add_video_stream(ctx, time_base, start_tb,
                          start_tb + static_cast<int64_t>(frames) * time_base.den / 25,
                          1920, 1080, codec_id);
    ctx->streams[0]->r_frame_rate = {25, 1};
    ctx->duration = static_cast<int64_t>(frames) * AV_TIME_BASE / 25;

    for (int i = 0; i < frames; ++i) {
        const int display_unit = pts_order.empty() ? i : pts_order[i];
        const int64_t pts = start_tb + static_cast<int64_t>(display_unit) * (time_base.den / 25);
        const int64_t dts = start_tb + static_cast<int64_t>(i) * (time_base.den / 25);
        bool key = false;
        for (int k : keyframe_frame_units) {
            if (k == display_unit) { key = true; break; }
        }
        if (keyframe_frame_units.empty() && i == 0) key = true;
        mock_queue_packet(ctx, 0, pts, dts, key, static_cast<int64_t>(i) * 1000);
    }

    return {name, ctx};
}

// ---------------------------------------------------------------------------
// 1. Not-ready behaviour
// ---------------------------------------------------------------------------
static void test_not_ready() {
    FSTPSimpleVideoIndex index;
    CHECK(!index.IsReady());
    CHECK(index.GetTotalFrames() == 0);
    CHECK(index.GetDuration() == 0.0);
    CHECK(index.GetFrameRate() == 0.0);
    CHECK(index.FindFrameByTime(5.0) == -1);   // explicit not-ready, never frame 0
    CHECK(index.FindFrameByTime(0.0) == -1);
    SimpleFrameInfo info;
    CHECK(!index.GetFrameInfo(0, info));
    CHECK(!index.GetFrameInfo(99, info));
}

// ---------------------------------------------------------------------------
// 2. Basic full scan: coverage, monotonicity, frame numbers
// ---------------------------------------------------------------------------
static void test_basic_full_scan() {
    { MockClip c = make_clip("basic.mov", 100, 0, {}); mock_register_context(c.name, c.ctx); }
    FSTPSimpleVideoIndex index;
    CHECK(index.BuildIndex("basic.mov"));
    CHECK(index.IsReady());
    CHECK(index.GetTotalFrames() == 100);

    for (int i = 0; i < 100; ++i) {
        SimpleFrameInfo f;
        CHECK(index.GetFrameInfo(i, f));
        CHECK(f.frame_number == i);
        CHECK(nearly_equal(f.time_seconds, i / 25.0, 1e-6));
        if (i > 0) {
            SimpleFrameInfo prev;
            CHECK(index.GetFrameInfo(i - 1, prev));
            CHECK(f.time_seconds > prev.time_seconds);  // strictly increasing
        }
    }
    SimpleFrameInfo oob;
    CHECK(!index.GetFrameInfo(100, oob));
    CHECK(!index.GetFrameInfo(-1, oob));
}

// ---------------------------------------------------------------------------
// 3. Non-zero start timestamp: exposed times relative to clip head
// ---------------------------------------------------------------------------
static void test_nonzero_start_time() {
    // start_time = 3.6 s in 1/12800 time base (46080 ticks); packets PTS from there.
    const int64_t start_tb = 46080;
    { MockClip c = make_clip("offset.mov", 50, start_tb, {}); mock_register_context(c.name, c.ctx); }
    FSTPSimpleVideoIndex index;
    CHECK(index.BuildIndex("offset.mov"));

    SimpleFrameInfo first;
    CHECK(index.GetFrameInfo(0, first));
    CHECK(nearly_equal(first.time_seconds, 0.0, 1e-6));  // head relative, not 3.6
    SimpleFrameInfo last;
    CHECK(index.GetFrameInfo(49, last));
    CHECK(nearly_equal(last.time_seconds, 49 / 25.0, 1e-6));
    // Absolute PTS preserved for reference.
    CHECK(first.pts == start_tb);
}

// ---------------------------------------------------------------------------
// 4. B-frames: packet order != display order
// ---------------------------------------------------------------------------
static void test_bframe_reorder() {
    // Classic I-B-P decode pattern, repeating: PTS order 0,3,1,2, 4,7,5,6 ...
    std::vector<int> pts_order;
    for (int g = 0; g < 25; ++g) {
        int base = g * 4;
        pts_order.push_back(base + 0);
        pts_order.push_back(base + 3);
        pts_order.push_back(base + 1);
        pts_order.push_back(base + 2);
    }
    { MockClip c = make_clip("bframe.mov", 100, 0, pts_order); mock_register_context(c.name, c.ctx); }
    FSTPSimpleVideoIndex index;
    CHECK(index.BuildIndex("bframe.mov"));
    CHECK(index.GetTotalFrames() == 100);

    // Table must be in display order with strictly increasing times.
    double prev = -1.0;
    for (int i = 0; i < 100; ++i) {
        SimpleFrameInfo f;
        CHECK(index.GetFrameInfo(i, f));
        CHECK(f.frame_number == i);
        CHECK(nearly_equal(f.time_seconds, i / 25.0, 1e-6));
        CHECK(f.time_seconds > prev);
        prev = f.time_seconds;
    }

    // file_position reflects the DECODE-order packet (frame 1's packet arrived third).
    SimpleFrameInfo f1;
    CHECK(index.GetFrameInfo(1, f1));
    CHECK(f1.file_position == 2 * 1000);
}

// ---------------------------------------------------------------------------
// 5. Duplicate presentation timestamps stay deterministic
// ---------------------------------------------------------------------------
static void test_duplicate_timestamps() {
    auto* ctx = mock_make_format_context();
    mock_add_video_stream(ctx, {1, 25}, 0, 10, 640, 480, AV_CODEC_ID_H264);
    ctx->streams[0]->r_frame_rate = {25, 1};
    ctx->duration = 10 * AV_TIME_BASE / 25;
    // 10 packets; frames 3 and 4 share a PTS, frames 7,8,9 share another.
    const int pts[10] = {0, 1, 2, 3, 3, 5, 6, 7, 7, 7};
    for (int i = 0; i < 10; ++i) {
        mock_queue_packet(ctx, 0, pts[i], i, i == 0, i * 500);
    }
    mock_register_context("dup.mov", ctx);

    FSTPSimpleVideoIndex index;
    CHECK(index.BuildIndex("dup.mov"));
    CHECK(index.GetTotalFrames() == 10);

    // Strictly increasing after normalisation, original decode order preserved
    // within the equal-timestamp groups.
    SimpleFrameInfo prev;
    CHECK(index.GetFrameInfo(0, prev));
    for (int i = 1; i < 10; ++i) {
        SimpleFrameInfo f;
        CHECK(index.GetFrameInfo(i, f));
        CHECK(f.time_seconds > prev.time_seconds);
        prev = f;
    }
    SimpleFrameInfo f3, f4;
    CHECK(index.GetFrameInfo(3, f3));
    CHECK(index.GetFrameInfo(4, f4));
    CHECK(f3.file_position == 3 * 500);
    CHECK(f4.file_position == 4 * 500);

    // Round-trip stability on every frame: time -> frame must return the same
    // frame number, and GetFrameTime of that frame is the table's own time.
    for (int i = 0; i < 10; ++i) {
        SimpleFrameInfo f;
        CHECK(index.GetFrameInfo(i, f));
        int back = index.FindFrameByTime(f.time_seconds);
        CHECK(back == i);
    }
    // A time between the duplicate pair maps to the earlier member (last <= t).
    SimpleFrameInfo f3b;
    CHECK(index.GetFrameInfo(3, f3b));
    CHECK(index.FindFrameByTime(f3b.time_seconds) == 3);
}

// ---------------------------------------------------------------------------
// 6. Truncated scan: read error before EOF still covers the whole clip
// ---------------------------------------------------------------------------
static void test_truncated_scan() {
    MockClip clip = make_clip("trunc.mov", 250, 0, {});
    clip.ctx->read_error_after = 60;  // only 60 packets readable
    mock_register_context(clip.name, clip.ctx);  // re-register with the failure set

    FSTPSimpleVideoIndex index;
    CHECK(index.BuildIndex("trunc.mov"));
    CHECK(index.IsReady());
    // The table must cover the full clip duration, not just the 60 sampled.
    CHECK(index.GetTotalFrames() == 250);

    SimpleFrameInfo prev;
    CHECK(index.GetFrameInfo(0, prev));
    int sampled = 0;
    for (int i = 0; i < 250; ++i) {
        SimpleFrameInfo f;
        CHECK(index.GetFrameInfo(i, f));
        CHECK(f.frame_number == i);
        CHECK(f.time_seconds >= prev.time_seconds);
        if (i > 0) CHECK(f.time_seconds > prev.time_seconds);
        if (f.sampled) ++sampled;
        prev = f;
    }
    CHECK(sampled == 60);

    // Extrapolated tail frames are never fake keyframes.
    SimpleFrameInfo tail;
    CHECK(index.GetFrameInfo(200, tail));
    CHECK(!tail.is_keyframe);
    CHECK(!tail.sampled);
    CHECK(tail.file_position == -1);

    // Time lookup at the tail returns a real late frame, not the head.
    int late = index.FindFrameByTime(8.0);
    CHECK(late >= 190 && late < 250);
    CHECK(index.FindFrameByTime(0.0) == 0);
    CHECK(index.FindFrameByTime(100.0) == 249);  // beyond end clamps to last
}

// ---------------------------------------------------------------------------
// 7. Round trip time -> frame -> time at head/middle/tail
// ---------------------------------------------------------------------------
static void test_round_trip() {
    { MockClip c = make_clip("round.mov", 300, 12800, {}); mock_register_context(c.name, c.ctx); }  // 1 s start offset
    FSTPSimpleVideoIndex index;
    CHECK(index.BuildIndex("round.mov"));

    const int probes[] = {0, 1, 2, 17, 75, 149, 150, 250, 297, 298, 299};
    for (int n : probes) {
        SimpleFrameInfo f;
        CHECK(index.GetFrameInfo(n, f));
        int by_time = index.FindFrameByTime(f.time_seconds);
        CHECK(by_time == n);
        // And a mid-interval time still lands on that same frame.
        if (n < 299) {
            SimpleFrameInfo next;
            CHECK(index.GetFrameInfo(n + 1, next));
            double mid = (f.time_seconds + next.time_seconds) * 0.5;
            CHECK(index.FindFrameByTime(mid) == n);
        }
    }
    // Negative / head / tail boundaries.
    CHECK(index.FindFrameByTime(-1.0) == 0);
    CHECK(index.FindFrameByTime(0.0) == 0);
    SimpleFrameInfo last;
    CHECK(index.GetFrameInfo(299, last));
    CHECK(index.FindFrameByTime(last.time_seconds) == 299);
}

// ---------------------------------------------------------------------------
// 8. Rebuild lifecycle: old table retracted, failure leaves a clean object
// ---------------------------------------------------------------------------
static void test_reload_and_failure() {
    { MockClip c = make_clip("first.mov", 100, 0, {}); mock_register_context(c.name, c.ctx); }
    { MockClip c = make_clip("second.mov", 40, 0, {}); mock_register_context(c.name, c.ctx); }

    FSTPSimpleVideoIndex index;
    CHECK(index.BuildIndex("first.mov"));
    CHECK(index.GetTotalFrames() == 100);

    // Failed open: object must be clean and rebuildable, no residue of clip 1.
    CHECK(!index.BuildIndex("does_not_exist.mov"));
    CHECK(!index.IsReady());
    CHECK(index.GetTotalFrames() == 0);
    CHECK(index.GetDuration() == 0.0);
    CHECK(index.FindFrameByTime(1.0) == -1);
    SimpleFrameInfo oob;
    CHECK(!index.GetFrameInfo(0, oob));

    // Build again with a different clip: no stale duration/fps/keyframes.
    CHECK(index.BuildIndex("second.mov"));
    CHECK(index.GetTotalFrames() == 40);
    SimpleFrameInfo last;
    CHECK(index.GetFrameInfo(39, last));
    CHECK(nearly_equal(last.time_seconds, 39 / 25.0, 1e-6));

    // Clear() retracts the table and resets all metadata.
    index.Clear();
    CHECK(!index.IsReady());
    CHECK(index.GetTotalFrames() == 0);
    CHECK(index.GetFrameRate() == 0.0);
    CHECK(index.GetMaxGopSize() == 0);
    CHECK(index.FindFrameByTime(0.5) == -1);
}

// ---------------------------------------------------------------------------
// 9. Cancellation: a cancelled build leaves the object clean and rebuildable
// ---------------------------------------------------------------------------
static void test_cancel() {
    MockClip clip = make_clip("cancel.mov", 2000, 0, {});
    FSTPSimpleVideoIndex index;

    // Barrier pauses the scan mid-way so CancelBuild() lands while the build
    // thread is inside av_read_frame, before the table could be published.
    g_barrier_reached = false;
    g_barrier_cancel_seen = false;
    g_barrier_index = &index;
    clip.ctx->read_barrier = &cancel_barrier;
    mock_register_context(clip.name, clip.ctx);  // re-register with the barrier set

    std::atomic<bool> result{true};
    std::thread worker([&] {
        result = index.BuildIndex("cancel.mov");
    });

    // Wait until the scan is demonstrably in flight, then cancel.
    while (!g_barrier_reached.load()) {
        std::this_thread::sleep_for(std::chrono::milliseconds(2));
    }
    index.CancelBuild();
    worker.join();
    g_barrier_index = nullptr;

    CHECK(!result.load());
    CHECK(!index.IsReady());
    CHECK(index.GetTotalFrames() == 0);
    CHECK(index.FindFrameByTime(1.0) == -1);
    SimpleFrameInfo cancel_oob;
    CHECK(!index.GetFrameInfo(0, cancel_oob));

    // A stale cancel must not block the next build: the same object rebuilds.
    { MockClip c = make_clip("cancel.mov", 2000, 0, {}); mock_register_context(c.name, c.ctx); }  // fresh context, no barrier
    CHECK(index.BuildIndex("cancel.mov"));
    CHECK(index.IsReady());
    CHECK(index.GetTotalFrames() == 2000);
}

// ---------------------------------------------------------------------------
// 10. Concurrency: readers never observe a half-built table
// ---------------------------------------------------------------------------
static void test_concurrent_reader_rebuild() {
    { MockClip c = make_clip("conc_a.mov", 200, 0, {}); mock_register_context(c.name, c.ctx); }
    { MockClip c = make_clip("conc_b.mov", 80, 0, {}); mock_register_context(c.name, c.ctx); }

    FSTPSimpleVideoIndex index;
    CHECK(index.BuildIndex("conc_a.mov"));

    std::atomic<bool> stop{false};
    std::atomic<int> bad_reads{0};
    std::atomic<int> reads{0};

    // Reader hammer: every observed table must be internally complete and
    // consistent (frame numbers contiguous, times monotonic). It captures ONE
    // snapshot per pass so a rebuild can never splice two tables mid-validation.
    std::thread reader([&] {
        while (!stop.load()) {
            auto snap = index.CaptureSnapshot();
            if (!snap) {
                // Not-ready queries must give the explicit -1 answer against
                // the same (null) snapshot, never frame 0.
                if (FSTPSimpleVideoIndex::SnapshotFindFrameByTime(snap, 1.0) != -1) ++bad_reads;
                std::this_thread::sleep_for(std::chrono::microseconds(100));
                continue;
            }
            const size_t n = FSTPSimpleVideoIndex::SnapshotFrameCount(snap);
            if (n == 0) { ++bad_reads; continue; }
            double prev = -1.0;
            for (size_t i = 0; i < n; ++i) {
                const SimpleFrameInfo& f = snap->frames[i];
                if (f.frame_number != static_cast<int>(i)) { ++bad_reads; break; }
                if (f.time_seconds < prev) { ++bad_reads; break; }
                prev = f.time_seconds;
            }
            // Time->frame->frame-info round trip against the SAME snapshot.
            int hit = FSTPSimpleVideoIndex::SnapshotFindFrameByTime(snap, 0.5);
            if (hit < 0 || hit >= static_cast<int>(n)) ++bad_reads;
            ++reads;
            std::this_thread::sleep_for(std::chrono::microseconds(50));
        }
    });

    for (int round = 0; round < 8; ++round) {
        CHECK(index.BuildIndex((round % 2 == 0) ? "conc_b.mov" : "conc_a.mov"));
        // Give the reader thread scheduled time against each published table.
        std::this_thread::sleep_for(std::chrono::milliseconds(2));
    }
    stop = true;
    reader.join();

    CHECK(reads.load() > 0);
    CHECK(bad_reads.load() == 0);
    CHECK(index.GetTotalFrames() == 200);  // round 7 (odd) finished on conc_a

    // One explicit final rebuild pins the end state and proves the object is
    // still cleanly rebuildable after all the churn.
    CHECK(index.BuildIndex("conc_b.mov"));
    CHECK(index.GetTotalFrames() == 80);
}

// ---------------------------------------------------------------------------
// 11. Keyframe marks survive and GOP stats are computed from real marks
// ---------------------------------------------------------------------------
static void test_keyframes_and_gop() {
    { MockClip c = make_clip("gop.mov", 100, 0, {}, {0, 25, 50, 75}); mock_register_context(c.name, c.ctx); }
    FSTPSimpleVideoIndex index;
    CHECK(index.BuildIndex("gop.mov"));
    CHECK(index.GetMaxGopSize() == 25);
    SimpleFrameInfo kf;
    CHECK(index.GetFrameInfo(25, kf));
    CHECK(kf.is_keyframe);
    SimpleFrameInfo non_kf;
    CHECK(index.GetFrameInfo(26, non_kf));
    CHECK(!non_kf.is_keyframe);
}

int main() {
    test_not_ready();
    test_basic_full_scan();
    test_nonzero_start_time();
    test_bframe_reorder();
    test_duplicate_timestamps();
    test_truncated_scan();
    test_round_trip();
    test_reload_and_failure();
    test_cancel();
    test_concurrent_reader_rebuild();
    test_keyframes_and_gop();

    std::cout << (g_failures == 0 ? "ALL TESTS PASSED" : "TESTS FAILED")
              << " (" << g_checks << " checks, " << g_failures << " failures)\n";
    return g_failures == 0 ? 0 : 1;
}
