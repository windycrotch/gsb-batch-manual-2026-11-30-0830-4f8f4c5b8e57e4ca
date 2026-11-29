#include "FSTPSimpleVideoIndex.h"
#include <iostream>
#include <algorithm>
#include <cctype>
#include <cmath>

extern "C" {
#include <libavformat/version.h>
#include <libavcodec/avcodec.h>
}

// Debug control: set to true to enable verbose logging
static constexpr bool ENABLE_INDEX_DEBUG = false;

// Hard safety cap: no real clip has more frames than this; protects against
// corrupted duration metadata causing a giant allocation.
static constexpr size_t kMaxReasonableFrames = 10'000'000;

// ---------------------------------------------------------------------------
// Per-build working context. Everything here is local to the BuildIndex() call;
// nothing reader-visible is touched until FinalizeAndPublish() atomically swaps
// the finished snapshot in.
// ---------------------------------------------------------------------------
struct FSTPSimpleVideoIndex::BuildContext {
    std::string file_path;
    uint64_t generation = 0;

    AVFormatContext* fmt_ctx = nullptr;
    int video_stream_idx = -1;

    std::unique_ptr<SimpleIndexSnapshot> snapshot;

    // Metadata scratch (copied into the snapshot on publish).
    AVRational time_base = {1, 25};
    int64_t start_time = 0;
    double frame_rate = 25.0;
    double duration = 0.0;
    int width = 0;
    int height = 0;
    std::string codec_name;
    bool intraframe_codec = false;
};

FSTPSimpleVideoIndex::FSTPSimpleVideoIndex() = default;

FSTPSimpleVideoIndex::~FSTPSimpleVideoIndex() {
    Clear();
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

void FSTPSimpleVideoIndex::Clear() {
    // Every in-flight build captured the previous generation and will stop at
    // its next packet boundary without publishing (its snapshot is stale).
    m_cancel_requested.store(true, std::memory_order_relaxed);
    m_generation.fetch_add(1, std::memory_order_acq_rel);
    m_build_progress.store(0.0, std::memory_order_relaxed);
    m_snapshot.store(nullptr, std::memory_order_release);
}

void FSTPSimpleVideoIndex::CancelBuild() {
    m_cancel_requested.store(true, std::memory_order_relaxed);
}

bool FSTPSimpleVideoIndex::BuildIndex(const std::string& video_file) {
    // Retract the previous table FIRST: from this point on readers get explicit
    // not-ready results, never the previous clip's frames. A fresh generation
    // invalidates any build still running from an earlier call.
    m_cancel_requested.store(true, std::memory_order_relaxed);
    const uint64_t generation = m_generation.fetch_add(1, std::memory_order_acq_rel) + 1;
    m_cancel_requested.store(false, std::memory_order_relaxed);
    m_build_progress.store(0.0, std::memory_order_relaxed);
    m_snapshot.store(nullptr, std::memory_order_release);

    BuildContext ctx;
    ctx.file_path = video_file;
    ctx.generation = generation;
    ctx.snapshot = std::make_unique<SimpleIndexSnapshot>();

    auto aborted = [&]() {
        return m_cancel_requested.load(std::memory_order_relaxed) ||
               m_generation.load(std::memory_order_acquire) != generation;
    };

    if (!OpenFile(ctx)) {
        // Object stays in the clean not-ready state — safe to BuildIndex again.
        return false;
    }

    ExtractMetadata(ctx);

    if (aborted()) {
        avformat_close_input(&ctx.fmt_ctx);
        return false;
    }

    // Fast path: synthesise the table from container index entries / stream
    // metadata without scanning packets.
    bool ok = BuildIndexFromStreamInfo(ctx);

    if (!ok && ctx.intraframe_codec) {
        ok = BuildIndexIntraframe(ctx);
        avformat_close_input(&ctx.fmt_ctx);
        if (ok) {
            return FinalizeAndPublish(ctx, /*truncated=*/false);
        }
        // Fall through to a packet scan if the seek-sampling approach failed.
        if (aborted()) {
            return false;
        }
        if (!OpenFile(ctx)) {
            return false;
        }
        ExtractMetadata(ctx);
    } else if (ok) {
        avformat_close_input(&ctx.fmt_ctx);
        return FinalizeAndPublish(ctx, /*truncated=*/false);
    }

    // Default path: full packet scan, no sample caps — the table must cover the
    // whole clip. Read errors (as opposed to clean EOF) are reported as
    // truncation and the tail is extrapolated in FinalizeAndPublish().
    ok = BuildIndexByPacketScan(ctx);
    avformat_close_input(&ctx.fmt_ctx);

    if (!ok) {
        return false;  // cancellation, or no frames at all
    }
    return FinalizeAndPublish(ctx, ctx.snapshot->truncated);
}

// ---------------------------------------------------------------------------
// File opening / metadata
// ---------------------------------------------------------------------------

bool FSTPSimpleVideoIndex::OpenFile(BuildContext& ctx) {
    ctx.fmt_ctx = nullptr;
    ctx.video_stream_idx = -1;

    int ret = avformat_open_input(&ctx.fmt_ctx, ctx.file_path.c_str(), nullptr, nullptr);
    if (ret < 0) {
        char error_buf[AV_ERROR_MAX_STRING_SIZE];
        av_strerror(ret, error_buf, sizeof(error_buf));
        std::cerr << "[SimpleIndex] Failed to open file: " << error_buf << std::endl;
        return false;
    }

    ret = avformat_find_stream_info(ctx.fmt_ctx, nullptr);
    if (ret < 0) {
        char error_buf[AV_ERROR_MAX_STRING_SIZE];
        av_strerror(ret, error_buf, sizeof(error_buf));
        std::cerr << "[SimpleIndex] Failed to find stream info: " << error_buf << std::endl;
        avformat_close_input(&ctx.fmt_ctx);
        return false;
    }

    for (unsigned int i = 0; i < ctx.fmt_ctx->nb_streams; i++) {
        if (ctx.fmt_ctx->streams[i]->codecpar->codec_type == AVMEDIA_TYPE_VIDEO) {
            ctx.video_stream_idx = static_cast<int>(i);
            break;
        }
    }

    if (ctx.video_stream_idx == -1) {
        std::cerr << "[SimpleIndex] No video stream found" << std::endl;
        avformat_close_input(&ctx.fmt_ctx);
        return false;
    }

    return true;
}

void FSTPSimpleVideoIndex::ExtractMetadata(BuildContext& ctx) {
    AVStream* video_stream = ctx.fmt_ctx->streams[ctx.video_stream_idx];
    ctx.time_base = video_stream->time_base;

    // Stream start_time: every time we expose is RELATIVE to the clip head.
    ctx.start_time = (video_stream->start_time != AV_NOPTS_VALUE) ? video_stream->start_time : 0;

    AVRational frame_rate = av_guess_frame_rate(ctx.fmt_ctx, video_stream, nullptr);
    if (frame_rate.num > 0 && frame_rate.den > 0) {
        ctx.frame_rate = av_q2d(frame_rate);
    } else {
        ctx.frame_rate = 25.0;  // fallback
    }

    AVCodecParameters* codec_params = video_stream->codecpar;
    if (codec_params) {
        ctx.width = codec_params->width;
        ctx.height = codec_params->height;

        const AVCodec* codec = avcodec_find_decoder(codec_params->codec_id);
        if (codec && codec->long_name) {
            ctx.codec_name = codec->long_name;
        } else if (codec && codec->name) {
            ctx.codec_name = codec->name;
        } else {
            ctx.codec_name = "Unknown";
        }

        ctx.intraframe_codec = false;
        switch (codec_params->codec_id) {
            case AV_CODEC_ID_DNXHD:  // includes DNxHR family
            case AV_CODEC_ID_PRORES:
                ctx.intraframe_codec = true;
                break;
            default:
                break;
        }

        if (!ctx.intraframe_codec) {
            std::string codec_name_lower = ctx.codec_name;
            for (char& ch : codec_name_lower) {
                ch = static_cast<char>(std::tolower(static_cast<unsigned char>(ch)));
            }
            if (codec_name_lower.find("dnx") != std::string::npos ||
                codec_name_lower.find("prores") != std::string::npos) {
                ctx.intraframe_codec = true;
            }
        }
    }

    if (ctx.fmt_ctx->duration != AV_NOPTS_VALUE) {
        ctx.duration = ctx.fmt_ctx->duration / static_cast<double>(AV_TIME_BASE);
    } else if (video_stream->duration != AV_NOPTS_VALUE) {
        ctx.duration = video_stream->duration * av_q2d(video_stream->time_base);
    } else {
        ctx.duration = 0.0;
    }

    if (ENABLE_INDEX_DEBUG) {
        std::cout << "[SimpleIndex] Metadata: " << ctx.width << "x" << ctx.height
                  << ", " << ctx.frame_rate << " fps, " << ctx.duration << " seconds"
                  << ", start_time=" << ctx.start_time
                  << ", codec: " << ctx.codec_name << std::endl;
    }
}

// ---------------------------------------------------------------------------
// Fast path: table from container index entries (no packet scan)
// ---------------------------------------------------------------------------

bool FSTPSimpleVideoIndex::BuildIndexFromStreamInfo(BuildContext& ctx) {
    AVStream* video_stream = ctx.fmt_ctx->streams[ctx.video_stream_idx];
    if (!video_stream || ctx.frame_rate <= 0.0) {
        return false;
    }

    int64_t total_frames = video_stream->nb_frames;
    if (total_frames <= 0) {
        total_frames = static_cast<int64_t>(std::llround(ctx.duration * ctx.frame_rate));
    }
    if (total_frames <= 0 || total_frames > static_cast<int64_t>(kMaxReasonableFrames)) {
        return false;
    }

    const double time_step = 1.0 / ctx.frame_rate;
    const double time_base_seconds = av_q2d(ctx.time_base);
    if (!(time_base_seconds > 0.0)) {
        return false;
    }

    std::vector<SimpleFrameInfo> frames(static_cast<size_t>(total_frames));
    for (int64_t i = 0; i < total_frames; ++i) {
        auto& frame = frames[static_cast<size_t>(i)];
        frame.frame_number = static_cast<int>(i);
        frame.time_seconds = i * time_step;
        frame.file_position = -1;
        frame.is_keyframe = false;
        frame.sampled = false;
        frame.pts = ctx.start_time +
                    static_cast<int64_t>(std::llround(frame.time_seconds / time_base_seconds));
    }

    bool has_keyframe_info = false;
#if LIBAVFORMAT_VERSION_MAJOR < 59
    if (video_stream->index_entries && video_stream->nb_index_entries > 0) {
        has_keyframe_info = true;
        const AVIndexEntry* entries = video_stream->index_entries;
        const int entry_count = video_stream->nb_index_entries;
        for (int i = 0; i < entry_count; ++i) {
            const int64_t timestamp = entries[i].timestamp;
            const double relative_seconds = (timestamp - ctx.start_time) * time_base_seconds;
            int frame_idx = static_cast<int>(std::llround(relative_seconds * ctx.frame_rate));
            frame_idx = std::clamp(frame_idx, 0, static_cast<int>(total_frames) - 1);
            frames[static_cast<size_t>(frame_idx)].is_keyframe = true;
        }
    }
#else
    const int entry_count = avformat_index_get_entries_count(video_stream);
    if (entry_count > 0) {
        has_keyframe_info = true;
        for (int i = 0; i < entry_count; ++i) {
            const AVIndexEntry* entry = avformat_index_get_entry(video_stream, i);
            if (!entry) {
                continue;
            }
            const int64_t timestamp = entry->timestamp;
            const double relative_seconds = (timestamp - ctx.start_time) * time_base_seconds;
            int frame_idx = static_cast<int>(std::llround(relative_seconds * ctx.frame_rate));
            frame_idx = std::clamp(frame_idx, 0, static_cast<int>(total_frames) - 1);
            frames[static_cast<size_t>(frame_idx)].is_keyframe = true;
        }
    }
#endif

    if (!has_keyframe_info) {
        const AVCodecParameters* codecpar = video_stream->codecpar;
        bool assume_all_i_frames = false;
        if (codecpar) {
            switch (codecpar->codec_id) {
                case AV_CODEC_ID_DNXHD:
                case AV_CODEC_ID_PRORES:
                    assume_all_i_frames = true;
                    break;
                default:
                    break;
            }
        }
        if (assume_all_i_frames) {
            for (auto& frame : frames) {
                frame.is_keyframe = true;
            }
            has_keyframe_info = true;
        } else {
            return false;
        }
    }

    if (!frames.empty() && !frames.front().is_keyframe) {
        frames.front().is_keyframe = true;
    }

    ctx.snapshot->frames = std::move(frames);
    return true;
}

// ---------------------------------------------------------------------------
// Intraframe codecs (DNxHD/ProRes): synthetic table corrected at seek anchors
// ---------------------------------------------------------------------------

bool FSTPSimpleVideoIndex::BuildIndexIntraframe(BuildContext& ctx) {
    const double time_base_seconds = av_q2d(ctx.time_base);
    double fps = (ctx.frame_rate > 0.0) ? ctx.frame_rate : 25.0;

    int64_t estimated_frames = static_cast<int64_t>(std::llround(ctx.duration * fps));
    if (estimated_frames <= 0) {
        estimated_frames = static_cast<int64_t>(fps * std::max(1.0, ctx.duration));
        if (estimated_frames <= 0) {
            estimated_frames = static_cast<int64_t>(fps * 60.0);  // fallback: 1 minute
        }
    }
    estimated_frames = std::clamp<int64_t>(estimated_frames, 1,
                                           static_cast<int64_t>(kMaxReasonableFrames));

    std::vector<SimpleFrameInfo> frames(static_cast<size_t>(estimated_frames));
    const double time_step = 1.0 / fps;
    for (size_t i = 0; i < frames.size(); ++i) {
        auto& frame = frames[i];
        frame.frame_number = static_cast<int>(i);
        frame.time_seconds = i * time_step;
        frame.file_position = -1;
        frame.is_keyframe = true;  // every frame is independently decodable
        frame.sampled = false;
        frame.pts = ctx.start_time +
                    static_cast<int64_t>(std::llround(frame.time_seconds / time_base_seconds));
    }

    const int sample_count = static_cast<int>(std::min<size_t>(frames.size(), 256));
    AVPacket* packet = av_packet_alloc();
    if (!packet) {
        return false;
    }

    for (int s = 0; s < sample_count; ++s) {
        if (m_cancel_requested.load(std::memory_order_relaxed) ||
            m_generation.load(std::memory_order_acquire) != ctx.generation) {
            av_packet_free(&packet);
            return false;
        }

        double ratio = (sample_count > 1)
                           ? static_cast<double>(s) / static_cast<double>(sample_count - 1)
                           : 0.0;
        size_t frame_idx = std::min<size_t>(
            frames.size() - 1,
            static_cast<size_t>(std::llround(ratio * (frames.size() - 1))));
        double sample_time = frames[frame_idx].time_seconds;
        int64_t target_pts =
            ctx.start_time + static_cast<int64_t>(std::llround(sample_time / time_base_seconds));

        if (av_seek_frame(ctx.fmt_ctx, ctx.video_stream_idx, target_pts,
                          AVSEEK_FLAG_BACKWARD) < 0) {
            continue;
        }

        int tries = 0;
        while (tries < 50 && av_read_frame(ctx.fmt_ctx, packet) >= 0) {
            ++tries;
            if (packet->stream_index != ctx.video_stream_idx) {
                av_packet_unref(packet);
                continue;
            }

            double actual_time = sample_time;
            if (packet->pts != AV_NOPTS_VALUE) {
                actual_time = (packet->pts - ctx.start_time) * time_base_seconds;
            } else if (packet->dts != AV_NOPTS_VALUE) {
                actual_time = (packet->dts - ctx.start_time) * time_base_seconds;
            }
            if (ctx.duration > 0.0) {
                actual_time = std::clamp(actual_time, 0.0, ctx.duration);
            }

            frames[frame_idx].time_seconds = actual_time;
            frames[frame_idx].pts = packet->pts;
            frames[frame_idx].dts = packet->dts;
            frames[frame_idx].file_position = packet->pos;
            frames[frame_idx].is_keyframe = true;
            frames[frame_idx].sampled = true;
            break;
        }
        av_packet_unref(packet);
    }

    av_packet_free(&packet);
    ctx.snapshot->frames = std::move(frames);
    return true;
}

// ---------------------------------------------------------------------------
// Default path: full packet scan (no truncation cap)
// ---------------------------------------------------------------------------

bool FSTPSimpleVideoIndex::BuildIndexByPacketScan(BuildContext& ctx) {
    auto& frames = ctx.snapshot->frames;

    const size_t estimated =
        std::min<size_t>(kMaxReasonableFrames,
                         static_cast<size_t>(std::max(0.0, ctx.duration * ctx.frame_rate)));
    if (estimated > 0) {
        frames.reserve(estimated);
    }

    const double time_base_seconds = av_q2d(ctx.time_base);
    const double fallback_frame_step = (ctx.frame_rate > 0.0) ? (1.0 / ctx.frame_rate) : 0.0;

    AVPacket* packet = av_packet_alloc();
    if (!packet) {
        std::cerr << "[SimpleIndex] Failed to allocate packet" << std::endl;
        return false;
    }

    int frame_count = 0;
    int packet_count = 0;
    bool read_error = false;
    int ret = 0;

    while (true) {
        if (m_cancel_requested.load(std::memory_order_relaxed) ||
            m_generation.load(std::memory_order_acquire) != ctx.generation) {
            av_packet_free(&packet);
            return false;
        }

        ret = av_read_frame(ctx.fmt_ctx, packet);
        if (ret < 0) {
            read_error = (ret != AVERROR_EOF);  // clean EOF is not truncation
            break;
        }
        packet_count++;

        if (packet->stream_index == ctx.video_stream_idx) {
            if (static_cast<size_t>(frame_count) >= kMaxReasonableFrames) {
                // Safety cap reached: treat the remainder as truncated.
                av_packet_unref(packet);
                read_error = true;
                break;
            }

            SimpleFrameInfo frame_info;
            frame_info.frame_number = frame_count;
            frame_info.pts = packet->pts;
            frame_info.dts = packet->dts;
            frame_info.file_position = packet->pos;
            frame_info.is_keyframe = (packet->flags & AV_PKT_FLAG_KEY) != 0;
            frame_info.sampled = true;

            // Relative display time (relative to clip head), with robust
            // fallbacks for streams that lack PTS.
            if (packet->pts != AV_NOPTS_VALUE) {
                frame_info.time_seconds = (packet->pts - ctx.start_time) * time_base_seconds;
            } else if (packet->dts != AV_NOPTS_VALUE) {
                frame_info.time_seconds = (packet->dts - ctx.start_time) * time_base_seconds;
            } else if (fallback_frame_step > 0.0) {
                frame_info.time_seconds = frame_count * fallback_frame_step;
            } else {
                frame_info.time_seconds = static_cast<double>(frame_count);
            }

            frames.push_back(frame_info);
            frame_count++;

            if (frame_count % 5000 == 0) {
                double denom = std::max(1.0, ctx.duration);
                m_build_progress.store(std::clamp(frames.back().time_seconds / denom, 0.0, 0.99),
                                       std::memory_order_relaxed);
            }
        }

        av_packet_unref(packet);
    }

    av_packet_free(&packet);

    if (read_error && ret != AVERROR_EOF) {
        char error_buf[AV_ERROR_MAX_STRING_SIZE];
        av_strerror(ret, error_buf, sizeof(error_buf));
        std::cerr << "[SimpleIndex] Packet scan stopped before EOF: " << error_buf
                  << " — index tail will be extrapolated" << std::endl;
    }

    if (frames.empty()) {
        std::cerr << "[SimpleIndex] No video frames found" << std::endl;
        return false;
    }

    ctx.snapshot->truncated = read_error;
    if (ENABLE_INDEX_DEBUG) {
        std::cout << "[SimpleIndex] Packet scan: " << packet_count << " packets, "
                  << frames.size() << " video frames"
                  << (read_error ? " (truncated)" : " (EOF)") << std::endl;
    }
    return true;
}

// ---------------------------------------------------------------------------
// Shared finalisation: display order, monotonic time, tail, publication
// ---------------------------------------------------------------------------

bool FSTPSimpleVideoIndex::FinalizeAndPublish(BuildContext& ctx, bool truncated) {
    auto& snapshot = ctx.snapshot;
    auto& frames = snapshot->frames;

    if (frames.empty()) {
        return false;
    }
    if (m_cancel_requested.load(std::memory_order_relaxed) ||
        m_generation.load(std::memory_order_acquire) != ctx.generation) {
        return false;
    }

    const double time_base_seconds = av_q2d(ctx.time_base);
    const double fallback_step = (ctx.frame_rate > 0.0) ? (1.0 / ctx.frame_rate) : (1.0 / 25.0);

    // --- 1. Display order --------------------------------------------------
    // Packet order is decode order (DTS); with B-frames it differs from display
    // order. stable_sort on the relative presentation time undoes the reordering
    // while keeping decode order for identical timestamps, so duplicate
    // timestamps can never make a frame drift to a different number.
    std::stable_sort(frames.begin(), frames.end(),
                     [](const SimpleFrameInfo& a, const SimpleFrameInfo& b) {
                         return a.time_seconds < b.time_seconds;
                     });

    // --- 2. Monotonic, clip-relative time ----------------------------------
    // Clamp negative lead-in to 0 and enforce non-decreasing times; equal
    // timestamps receive a deterministic sub-frame nudge so the table is
    // strictly increasing (the nudge is far below one frame period and never
    // crosses a neighbour).
    double prev_time = 0.0;
    for (size_t i = 0; i < frames.size(); ++i) {
        double t = frames[i].time_seconds;
        if (t < 0.0) {
            t = 0.0;
        }
        if (i > 0 && t <= prev_time) {
            const double epsilon = std::max(1e-9, fallback_step * 1e-6);
            t = prev_time + epsilon;
        }
        frames[i].time_seconds = t;
        prev_time = t;
    }

    // --- 3. Extrapolated tail when the scan was truncated ------------------
    // Only real packets carry keyframe marks; fabricated frames are never
    // marked as keyframes so seeks still land on real anchor points.
    const size_t scanned_count = frames.size();
    size_t expected_total = 0;
    if (truncated && ctx.duration > 0.0 && ctx.frame_rate > 0.0) {
        const double estimated = std::llround(ctx.duration * ctx.frame_rate);
        if (estimated >= 0.0 && estimated <= static_cast<double>(kMaxReasonableFrames)) {
            expected_total = static_cast<size_t>(estimated);
        }
    }

    if (expected_total > scanned_count && expected_total <= kMaxReasonableFrames) {
        double observed_step = 0.0;
        if (scanned_count > 1) {
            observed_step =
                (frames.back().time_seconds - frames.front().time_seconds) /
                static_cast<double>(scanned_count - 1);
        }
        const double step = (observed_step > 1e-9) ? observed_step : fallback_step;
        const double tail_epsilon = std::max(1e-9, step * 1e-6);

        double current_time = frames.back().time_seconds;
        frames.reserve(expected_total);
        for (size_t i = scanned_count; i < expected_total; ++i) {
            current_time += step;
            if (ctx.duration > 0.0 && current_time > ctx.duration) {
                // Do not pile duplicate times onto the duration boundary: keep
                // the tail strictly increasing even past the reported duration.
                current_time = frames.back().time_seconds + tail_epsilon;
            }

            SimpleFrameInfo frame;
            frame.frame_number = static_cast<int>(i);
            frame.time_seconds = current_time;
            frame.file_position = -1;
            frame.is_keyframe = false;
            frame.sampled = false;
            frame.dts = AV_NOPTS_VALUE;
            if (time_base_seconds > 0.0) {
                frame.pts = ctx.start_time +
                            static_cast<int64_t>(std::llround(current_time / time_base_seconds));
            } else {
                frame.pts = AV_NOPTS_VALUE;
            }
            frames.push_back(frame);
        }

        std::cout << "[SimpleIndex] Truncated scan: extrapolated "
                  << (frames.size() - scanned_count) << " tail frames ("
                  << scanned_count << " sampled → " << frames.size() << " total)" << std::endl;
    }

    // --- 4. Re-number in display order -------------------------------------
    for (size_t i = 0; i < frames.size(); ++i) {
        frames[i].frame_number = static_cast<int>(i);
    }

    // First displayed frame is always a valid seek anchor.
    frames.front().is_keyframe = true;

    // --- 5. GOP statistics over REAL keyframes only ------------------------
    int max_gop = 0;
    int current_gop = 0;
    for (const auto& frame : frames) {
        current_gop++;
        if (frame.is_keyframe) {
            max_gop = std::max(max_gop, current_gop);
            current_gop = 0;
        }
    }
    if (current_gop > 0) {
        max_gop = std::max(max_gop, current_gop);
    }

    // --- 6. Metadata into the snapshot -------------------------------------
    snapshot->time_base = ctx.time_base;
    snapshot->start_time = ctx.start_time;
    snapshot->frame_rate = ctx.frame_rate;
    snapshot->width = ctx.width;
    snapshot->height = ctx.height;
    snapshot->codec_name = ctx.codec_name;
    snapshot->max_gop_size = max_gop;
    snapshot->truncated = truncated;

    // The exposed duration must cover the whole table; never shrink below the
    // last frame's display time.
    snapshot->duration = std::max(ctx.duration, frames.back().time_seconds);

    // --- 7. Atomic publication ---------------------------------------------
    if (m_cancel_requested.load(std::memory_order_relaxed) ||
        m_generation.load(std::memory_order_acquire) != ctx.generation) {
        return false;
    }

    auto published = std::shared_ptr<const SimpleIndexSnapshot>(snapshot.release());
    m_snapshot.store(published, std::memory_order_release);
    m_build_progress.store(1.0, std::memory_order_relaxed);

    if (ENABLE_INDEX_DEBUG) {
        std::cout << "[SimpleIndex] Published " << published->frames.size()
                  << " frames, duration " << published->duration << "s, max GOP "
                  << published->max_gop_size << std::endl;
    }
    return true;
}

// ---------------------------------------------------------------------------
// Queries
// ---------------------------------------------------------------------------

size_t FSTPSimpleVideoIndex::GetTotalFrames() const {
    auto snapshot = m_snapshot.load(std::memory_order_acquire);
    return snapshot ? snapshot->frames.size() : 0;
}

double FSTPSimpleVideoIndex::GetDuration() const {
    auto snapshot = m_snapshot.load(std::memory_order_acquire);
    return snapshot ? snapshot->duration : 0.0;
}

double FSTPSimpleVideoIndex::GetFrameRate() const {
    auto snapshot = m_snapshot.load(std::memory_order_acquire);
    return snapshot ? snapshot->frame_rate : 0.0;
}

int FSTPSimpleVideoIndex::GetWidth() const {
    auto snapshot = m_snapshot.load(std::memory_order_acquire);
    return snapshot ? snapshot->width : 0;
}

int FSTPSimpleVideoIndex::GetHeight() const {
    auto snapshot = m_snapshot.load(std::memory_order_acquire);
    return snapshot ? snapshot->height : 0;
}

std::string FSTPSimpleVideoIndex::GetCodecName() const {
    auto snapshot = m_snapshot.load(std::memory_order_acquire);
    return snapshot ? snapshot->codec_name : std::string();
}

int FSTPSimpleVideoIndex::GetMaxGopSize() const {
    auto snapshot = m_snapshot.load(std::memory_order_acquire);
    return snapshot ? snapshot->max_gop_size : 0;
}

bool FSTPSimpleVideoIndex::GetFrameInfo(int frame_number, SimpleFrameInfo& out_info) const {
    return SnapshotFrameInfo(m_snapshot.load(std::memory_order_acquire), frame_number, out_info);
}

bool FSTPSimpleVideoIndex::SnapshotFrameInfo(
    const std::shared_ptr<const SimpleIndexSnapshot>& snapshot,
    int frame_number, SimpleFrameInfo& out_info) {
    if (!snapshot || frame_number < 0 ||
        frame_number >= static_cast<int>(snapshot->frames.size())) {
        return false;
    }
    out_info = snapshot->frames[static_cast<size_t>(frame_number)];
    return true;
}

int FSTPSimpleVideoIndex::FindFrameByTime(double time_seconds) const {
    return SnapshotFindFrameByTime(m_snapshot.load(std::memory_order_acquire), time_seconds);
}

int FSTPSimpleVideoIndex::SnapshotFindFrameByTime(
    const std::shared_ptr<const SimpleIndexSnapshot>& snapshot, double time_seconds) {
    if (!snapshot || snapshot->frames.empty()) {
        // Explicit not-ready / empty result — never masquerade as frame 0.
        return -1;
    }

    const auto& frames = snapshot->frames;

    if (time_seconds < 0.0 || time_seconds <= frames.front().time_seconds) {
        return 0;
    }
    if (time_seconds >= frames.back().time_seconds) {
        return static_cast<int>(frames.size()) - 1;
    }

    // Last frame with time_seconds <= target. The table is strictly increasing
    // after finalisation, so upper_bound gives an exact answer in O(log n).
    auto it = std::upper_bound(
        frames.begin(), frames.end(), time_seconds,
        [](double value, const SimpleFrameInfo& frame) { return value < frame.time_seconds; });
    int index = static_cast<int>(it - frames.begin()) - 1;
    return std::clamp(index, 0, static_cast<int>(frames.size()) - 1);
}
