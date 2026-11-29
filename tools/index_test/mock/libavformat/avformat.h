// Minimal FFmpeg API mock — just enough surface to compile and exercise
// FSTPSimpleVideoIndex without a real FFmpeg installation. Test-only.
//
// The production header includes FFmpeg inside an `extern "C"` block, so the
// mock must switch back to C++ linkage for its STL-using declarations.
#pragma once

extern "C++" {

#include <cstdint>
#include <cstddef>
#include <deque>
#include <string>
#include <vector>

// ---- rationals / time -----------------------------------------------------
struct AVRational { int num; int den; };
static inline double av_q2d(AVRational r) {
    return r.den ? static_cast<double>(r.num) / static_cast<double>(r.den) : 0.0;
}
static inline int64_t av_rescale_q(int64_t a, AVRational bq, AVRational cq) {
    if (bq.den == 0 || cq.num == 0) return 0;
    return static_cast<int64_t>(static_cast<double>(a) * av_q2d(bq) / av_q2d(cq));
}

constexpr int64_t AV_NOPTS_VALUE = static_cast<int64_t>(0x8000000000000000LL);
constexpr int AV_TIME_BASE = 1000000;
constexpr int AVSEEK_FLAG_BACKWARD = 1;
constexpr int AVERROR_EOF = -541478725;
constexpr int AV_ERROR_MAX_STRING_SIZE = 256;

static inline char* av_make_error_string(char* buf, size_t size, int err) {
    (void)err;
    if (size) buf[0] = '\0';
    return buf;
}
static inline void av_strerror(int err, char* buf, size_t size) {
    (void)err;
    if (size) buf[0] = '\0';
}

// ---- media types ----------------------------------------------------------
enum AVMediaType { AVMEDIA_TYPE_VIDEO = 0, AVMEDIA_TYPE_AUDIO = 1 };
enum AVCodecID { AV_CODEC_ID_NONE = 0, AV_CODEC_ID_H264 = 27, AV_CODEC_ID_DNXHD = 98, AV_CODEC_ID_PRORES = 102 };

struct AVCodecParameters {
    AVMediaType codec_type = AVMEDIA_TYPE_VIDEO;
    AVCodecID codec_id = AV_CODEC_ID_H264;
    int width = 0;
    int height = 0;
};

struct AVCodec {
    const char* name = "mock";
    const char* long_name = "Mock Codec";
};

constexpr int LIBAVFORMAT_VERSION_MAJOR = 60;

struct AVIndexEntry {
    int64_t timestamp;
};

struct AVStream {
    int index = 0;
    AVRational time_base{1, 25};
    AVRational avg_frame_rate{25, 1};
    AVRational r_frame_rate{25, 1};
    int64_t start_time = AV_NOPTS_VALUE;
    int64_t duration = AV_NOPTS_VALUE;
    int64_t nb_frames = 0;
    AVCodecParameters* codecpar = nullptr;
    AVIndexEntry* index_entries = nullptr;
    int nb_index_entries = 0;
};

// ---- packets --------------------------------------------------------------
constexpr int AV_PKT_FLAG_KEY = 0x0001;

struct AVPacket {
    int stream_index = 0;
    int64_t pts = AV_NOPTS_VALUE;
    int64_t dts = AV_NOPTS_VALUE;
    int64_t pos = -1;
    int flags = 0;
    int size = 0;
};

static inline AVPacket* av_packet_alloc() { return new AVPacket(); }
static inline void av_packet_free(AVPacket** p) { delete *p; *p = nullptr; }
static inline void av_packet_unref(AVPacket*) {}

// ---- format context: fake demuxer -----------------------------------------
struct AVFormatContext {
    std::vector<AVStream*> streams;
    unsigned int nb_streams = 0;  // kept in sync by the test helpers
    int64_t duration = AV_NOPTS_VALUE;  // microseconds
    // Scripted packet queue (all streams mixed, as av_read_frame returns them).
    std::deque<AVPacket> packet_queue;
    bool fail_stream_info = false;
    bool fail_open = false;
    // When >= 0, reads fail with a non-EOF error after this many packets.
    int read_error_after = -1;
    int packets_read = 0;
    // Test barrier: when non-null, av_read_frame invokes it once per packet so
    // tests can drive cancellation deterministically mid-scan.
    void (*read_barrier)(int packets_read) = nullptr;
};

// Test helper: build a fake context owned by the test (avformat_close_input frees it).
AVFormatContext* mock_make_format_context();
void mock_add_video_stream(AVFormatContext* ctx, AVRational time_base, int64_t start_time,
                           int64_t duration_tb, int width, int height, AVCodecID codec_id,
                           const std::vector<AVIndexEntry>& index_entries = {});
void mock_queue_packet(AVFormatContext* ctx, int stream_index, int64_t pts, int64_t dts,
                       bool keyframe, int64_t pos);

extern "C" {

int avformat_open_input(AVFormatContext** ctx, const char* url, void* fmt, void** options);
void avformat_close_input(AVFormatContext** ctx);
int avformat_find_stream_info(AVFormatContext* ctx, void* options);
int av_read_frame(AVFormatContext* ctx, AVPacket* pkt);
int av_seek_frame(AVFormatContext* ctx, int stream_index, int64_t timestamp, int flags);
unsigned avformat_version(void);
int avformat_index_get_entries_count(const AVStream* st);
const AVIndexEntry* avformat_index_get_entry(const AVStream* st, int idx);
AVRational av_guess_frame_rate(AVFormatContext* ctx, AVStream* stream, void* frame);

// ---- codec ----------------------------------------------------------------
const AVCodec* avcodec_find_decoder(AVCodecID id);

}  // extern "C"

}  // extern "C++"
