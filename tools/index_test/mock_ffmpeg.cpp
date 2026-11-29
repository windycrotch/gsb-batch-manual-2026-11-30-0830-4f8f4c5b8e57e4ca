// Mock FFmpeg demuxer implementation for the index unit tests.
#include "libavformat/avformat.h"

#include <map>
#include <memory>

namespace {

// A reusable script: mock_register_context stores the packet/stream recipe and
// avformat_open_input materialises a fresh AVFormatContext from it every time,
// so the same "file" can be opened repeatedly (reload tests).
struct ClipScript {
    struct PacketScript {
        int stream_index;
        int64_t pts;
        int64_t dts;
        bool keyframe;
        int64_t pos;
    };
    struct StreamScript {
        AVRational time_base;
        AVRational r_frame_rate;
        int64_t start_time;
        int64_t duration;
        int width;
        int height;
        AVCodecID codec_id;
        std::vector<AVIndexEntry> index_entries;
    };
    std::vector<StreamScript> streams;
    std::vector<PacketScript> packets;
    int64_t format_duration = AV_NOPTS_VALUE;
    int read_error_after = -1;
    void (*read_barrier)(int) = nullptr;
};

std::map<std::string, ClipScript>& registry() {
    static std::map<std::string, ClipScript> reg;
    return reg;
}

const AVCodec kMockH264{"h264", "H.264 / AVC / MPEG-4 AVC"};
const AVCodec kMockDnxhd{"dnxhd", "VC3/DNxHD"};
const AVCodec kMockProres{"prores", "Apple ProRes"};

}  // namespace

// C++ linkage test helpers (declared in the mock header outside extern "C").
// Consumes ctx (frees it): the reusable script is what remains in the registry.
void mock_register_context(const std::string& name, AVFormatContext* ctx) {
    ClipScript script;
    script.format_duration = ctx->duration;
    for (const AVStream* st : ctx->streams) {
        ClipScript::StreamScript ss;
        ss.time_base = st->time_base;
        ss.r_frame_rate = st->r_frame_rate;
        ss.start_time = st->start_time;
        ss.duration = st->duration;
        ss.width = st->codecpar->width;
        ss.height = st->codecpar->height;
        ss.codec_id = st->codecpar->codec_id;
        for (int i = 0; i < st->nb_index_entries; ++i) {
            ss.index_entries.push_back(st->index_entries[i]);
        }
        script.streams.push_back(ss);
    }
    // The packet queue holds the scripted packets in order.
    for (const AVPacket& pkt : ctx->packet_queue) {
        script.packets.push_back(
            {pkt.stream_index, pkt.pts, pkt.dts, (pkt.flags & AV_PKT_FLAG_KEY) != 0, pkt.pos});
    }
    script.read_error_after = ctx->read_error_after;
    script.read_barrier = ctx->read_barrier;
    registry()[name] = std::move(script);
    avformat_close_input(&ctx);
}

AVFormatContext* mock_make_format_context() {
    return new AVFormatContext();
}

void mock_add_video_stream(AVFormatContext* ctx, AVRational time_base, int64_t start_time,
                           int64_t duration_tb, int width, int height, AVCodecID codec_id,
                           const std::vector<AVIndexEntry>& index_entries) {
    auto* par = new AVCodecParameters();
    par->codec_type = AVMEDIA_TYPE_VIDEO;
    par->codec_id = codec_id;
    par->width = width;
    par->height = height;

    auto* st = new AVStream();
    st->index = 0;
    st->time_base = time_base;
    st->avg_frame_rate = {25, 1};
    st->r_frame_rate = {25, 1};
    st->start_time = start_time;
    st->duration = duration_tb;
    st->codecpar = par;
    st->nb_frames = 0;
    if (!index_entries.empty()) {
        st->nb_index_entries = static_cast<int>(index_entries.size());
        st->index_entries = new AVIndexEntry[st->nb_index_entries];
        for (int i = 0; i < st->nb_index_entries; ++i) {
            st->index_entries[i] = index_entries[i];
        }
    }
    ctx->streams.push_back(st);
    ctx->nb_streams = static_cast<unsigned int>(ctx->streams.size());
}

void mock_queue_packet(AVFormatContext* ctx, int stream_index, int64_t pts, int64_t dts,
                       bool keyframe, int64_t pos) {
    AVPacket pkt;
    pkt.stream_index = stream_index;
    pkt.pts = pts;
    pkt.dts = dts;
    pkt.pos = pos;
    pkt.flags = keyframe ? AV_PKT_FLAG_KEY : 0;
    pkt.size = 100;
    ctx->packet_queue.push_back(pkt);
}

// FFmpeg-compatible C ABI.
extern "C" {

int avformat_open_input(AVFormatContext** ctx, const char* url, void*, void**) {
    auto it = registry().find(url ? url : "");
    if (it == registry().end()) {
        return -2;  // AVERROR_FILE_NOT_FOUND-ish
    }
    const ClipScript& script = it->second;
    AVFormatContext* c = new AVFormatContext();
    c->duration = script.format_duration;
    for (const auto& ss : script.streams) {
        auto* par = new AVCodecParameters();
        par->codec_type = AVMEDIA_TYPE_VIDEO;
        par->codec_id = ss.codec_id;
        par->width = ss.width;
        par->height = ss.height;

        auto* st = new AVStream();
        st->index = 0;
        st->time_base = ss.time_base;
        st->avg_frame_rate = {25, 1};
        st->r_frame_rate = ss.r_frame_rate;
        st->start_time = ss.start_time;
        st->duration = ss.duration;
        st->codecpar = par;
        st->nb_frames = 0;
        if (!ss.index_entries.empty()) {
            st->nb_index_entries = static_cast<int>(ss.index_entries.size());
            st->index_entries = new AVIndexEntry[st->nb_index_entries];
            for (int i = 0; i < st->nb_index_entries; ++i) {
                st->index_entries[i] = ss.index_entries[i];
            }
        }
        c->streams.push_back(st);
        c->nb_streams++;
    }
    for (const auto& p : script.packets) {
        AVPacket pkt;
        pkt.stream_index = p.stream_index;
        pkt.pts = p.pts;
        pkt.dts = p.dts;
        pkt.pos = p.pos;
        pkt.flags = p.keyframe ? AV_PKT_FLAG_KEY : 0;
        pkt.size = 100;
        c->packet_queue.push_back(pkt);
    }
    c->read_error_after = script.read_error_after;
    c->read_barrier = script.read_barrier;
    *ctx = c;
    return 0;
}

void avformat_close_input(AVFormatContext** ctx) {
    if (!ctx || !*ctx) return;
    for (AVStream* st : (*ctx)->streams) {
        delete st->codecpar;
        delete[] st->index_entries;
        delete st;
    }
    delete *ctx;
    *ctx = nullptr;
}

int avformat_find_stream_info(AVFormatContext* ctx, void*) {
    return ctx->fail_stream_info ? -1 : 0;
}

int av_read_frame(AVFormatContext* ctx, AVPacket* pkt) {
    if (ctx->read_error_after >= 0 && ctx->packets_read >= ctx->read_error_after) {
        return -100;  // non-EOF read error → truncated scan
    }
    if (ctx->packet_queue.empty()) {
        return AVERROR_EOF;
    }
    *pkt = ctx->packet_queue.front();
    ctx->packet_queue.pop_front();
    ctx->packets_read++;
    if (ctx->read_barrier) {
        ctx->read_barrier(ctx->packets_read);
    }
    return 0;
}

int av_seek_frame(AVFormatContext*, int, int64_t, int) {
    return 0;  // intraframe sampling: always "succeed", queue stays as-is
}

unsigned avformat_version(void) {
    return (60u << 16);
}

int avformat_index_get_entries_count(const AVStream* st) {
    return st->nb_index_entries;
}

const AVIndexEntry* avformat_index_get_entry(const AVStream* st, int idx) {
    if (idx < 0 || idx >= st->nb_index_entries) return nullptr;
    return &st->index_entries[idx];
}

AVRational av_guess_frame_rate(AVFormatContext*, AVStream* stream, void*) {
    return stream ? stream->r_frame_rate : AVRational{25, 1};
}

const AVCodec* avcodec_find_decoder(AVCodecID id) {
    switch (id) {
        case AV_CODEC_ID_DNXHD: return &kMockDnxhd;
        case AV_CODEC_ID_PRORES: return &kMockProres;
        default: return &kMockH264;
    }
}

}  // extern "C"
