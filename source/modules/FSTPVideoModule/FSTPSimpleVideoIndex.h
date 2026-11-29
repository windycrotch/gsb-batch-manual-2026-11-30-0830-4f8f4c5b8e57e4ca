#pragma once

#include <vector>
#include <string>
#include <memory>
#include <atomic>

extern "C" {
#include <libavformat/avformat.h>
#include <libavcodec/avcodec.h>
#include <libavutil/rational.h>
}

// One entry of the frame table. Every table published by FSTPSimpleVideoIndex is:
//   * complete (covers the whole clip — sampled frames plus, only if a scan was
//     physically truncated, a monotonically extrapolated tail);
//   * sorted by DISPLAY time (B-frame packet order is undone);
//   * time-monotonic (time_seconds never decreases; equal timestamps keep their
//     decode order through stable sorting);
//   * relative to the head of the clip (first displayed frame is at/near 0.0 even
//     when the stream's start_time is non-zero).
struct SimpleFrameInfo {
    int64_t pts = AV_NOPTS_VALUE;   // original packet PTS (stream time base), kept for reference
    int64_t dts = AV_NOPTS_VALUE;   // original packet DTS (decode order), kept for reference
    int64_t file_position = -1;     // packet byte position (-1 for extrapolated tail frames)
    double time_seconds = 0.0;      // display time relative to clip head, seconds, monotonic
    bool is_keyframe = false;
    int frame_number = 0;           // position in display order, 0-based
    bool sampled = false;           // true = observed in a packet, false = extrapolated tail
};

// Immutable, self-contained snapshot of a finished index build. It is built
// locally (off any reader-visible state) and only published atomically once
// complete, so concurrent queries can only ever observe a full old table or a
// full new table — never a half-built one.
struct SimpleIndexSnapshot {
    std::vector<SimpleFrameInfo> frames;
    double duration = 0.0;
    double frame_rate = 25.0;
    int width = 0;
    int height = 0;
    std::string codec_name;
    AVRational time_base = {1, 25};
    int64_t start_time = 0;         // stream start_time in stream time-base units
    int max_gop_size = 0;           // largest observed distance between real keyframes
    bool truncated = false;         // true if the packet scan did not reach EOF
};

// Thread-safe video frame index.
//
// Concurrency contract:
//   * BuildIndex()/Clear() may run while other threads call the const query
//     methods. The finished table is held in an atomic shared_ptr; each query
//     atomically captures that pointer once and then reads the immutable
//     snapshot lock-free. A reader therefore sees either the full old table or
//     the full new table, never a half-built one.
//   * While a rebuild is in progress the previously published table (if any) is
//     retracted immediately: IsReady() becomes false and queries return explicit
//     "not ready" results instead of frame 0. On success the new full table is
//     published; on failure/cancel the object stays in the clean empty state and
//     can be built again — no duration/fps/keyframe data of the previous clip
//     survives.
class FSTPSimpleVideoIndex {
public:
    FSTPSimpleVideoIndex();
    ~FSTPSimpleVideoIndex();

    FSTPSimpleVideoIndex(const FSTPSimpleVideoIndex&) = delete;
    FSTPSimpleVideoIndex& operator=(const FSTPSimpleVideoIndex&) = delete;

    // Synchronously build the index for video_file. Returns false (and leaves the
    // object in a clean not-ready state) on failure or cancellation.
    bool BuildIndex(const std::string& video_file);

    // Retract any published table and cancel an in-flight build. Resets every
    // clip-specific field so the object is ready for a fresh BuildIndex().
    void Clear();

    // Request cancellation of a build running on another thread. The build
    // observes the request at packet boundaries and returns false; the object
    // ends up in the clean not-ready state.
    void CancelBuild();

    // Whether a cancellation is currently pending (tests use this to synchronise
    // a barrier with the in-flight build; production code normally does not).
    bool IsCancelRequested() const { return m_cancel_requested.load(std::memory_order_relaxed); }

    // === READINESS ===
    // false while no complete table is published (before the first build, during
    // a rebuild, after a failed/cancelled build).
    bool IsReady() const { return m_snapshot.load(std::memory_order_acquire) != nullptr; }
    double GetBuildProgress() const { return m_build_progress.load(std::memory_order_relaxed); }

    // Capture the currently published table for a sequence of consistent reads.
    // Holding the returned shared_ptr keeps that exact table alive even if a
    // rebuild swaps in a new one meanwhile; null means "not ready". All the
    // metadata/navigation methods below are snapshot-based and safe on their own,
    // but multi-query logic should capture once and read from the same snapshot.
    std::shared_ptr<const SimpleIndexSnapshot> CaptureSnapshot() const {
        return m_snapshot.load(std::memory_order_acquire);
    }

    // Snapshot-based navigation: operate on a table previously captured with
    // CaptureSnapshot(), so a rebuild between calls cannot splice two tables.
    static size_t SnapshotFrameCount(const std::shared_ptr<const SimpleIndexSnapshot>& snapshot) {
        return snapshot ? snapshot->frames.size() : 0;
    }
    static bool SnapshotFrameInfo(const std::shared_ptr<const SimpleIndexSnapshot>& snapshot,
                                  int frame_number, SimpleFrameInfo& out_info);
    static int SnapshotFindFrameByTime(const std::shared_ptr<const SimpleIndexSnapshot>& snapshot,
                                       double time_seconds);

    // === METADATA (safe defaults while not ready) ===
    size_t GetTotalFrames() const;
    double GetDuration() const;
    double GetFrameRate() const;
    int GetWidth() const;
    int GetHeight() const;
    std::string GetCodecName() const;
    int GetMaxGopSize() const;

    // === NAVIGATION ===
    // Copies the entry at frame_number into out_info. Returns false when the
    // index is not ready or the frame number is out of range (out_info untouched).
    bool GetFrameInfo(int frame_number, SimpleFrameInfo& out_info) const;

    // Find the last frame whose display time is <= time_seconds (player-style
    // "hold the current frame until the next one's time"). Clamps to the first /
    // last frame. Returns -1 when the index is not ready — callers must treat -1
    // as "no answer yet", never as frame 0.
    int FindFrameByTime(double time_seconds) const;

private:
    // Published immutable table; null == not ready. atomic shared_ptr (C++20)
    // makes every load/store tear-free without an external lock.
    std::atomic<std::shared_ptr<const SimpleIndexSnapshot>> m_snapshot;

    // Build lifecycle. Each Clear()/BuildIndex() bumps the generation; a build
    // thread keeps the generation it started with and bails out as soon as it
    // changes, so a cancelled/stale build can never publish over a newer one.
    std::atomic<uint64_t> m_generation{0};
    std::atomic<bool> m_cancel_requested{false};
    std::atomic<double> m_build_progress{0.0};

    // Per-build working state (only touched by the thread running BuildIndex).
    struct BuildContext;

    bool OpenFile(BuildContext& ctx);
    void ExtractMetadata(BuildContext& ctx);
    bool BuildIndexFromStreamInfo(BuildContext& ctx);
    bool BuildIndexIntraframe(BuildContext& ctx);
    bool BuildIndexByPacketScan(BuildContext& ctx);

    // Shared finalisation for every build path: stable display-order sort,
    // monotonic time normalisation, extrapolated tail (truncated scans only),
    // frame numbering, GOP stats and atomic publication.
    bool FinalizeAndPublish(BuildContext& ctx, bool truncated);
};
