package mpegts

import (
	"bytes"
	"io"
	"sort"
	"sync"
	"testing"
	"time"

	"m7s.live/engine/v4/util"
)

// 本文件仅使用本地构造的 MPEG-TS 字节流,不依赖任何外部文件或网络。
// 覆盖五类场景:完整流、截断流、重复喂入、轨道(PMT)变更、并发读写。

// ---- 本地 TS 字节流构造工具 ----

type tsBuilder struct {
	data       []byte
	continuity map[uint16]byte
}

func newTSBuilder() *tsBuilder {
	return &tsBuilder{continuity: map[uint16]byte{}}
}

func (b *tsBuilder) header(pid uint16, start bool, afc byte) []byte {
	h := uint32(0x47)<<24 | uint32(pid)<<8 | uint32(afc)<<4 | uint32(b.continuity[pid]&0xf)
	if start {
		h |= 1 << 22
	}
	b.continuity[pid] = (b.continuity[pid] + 1) & 0xf
	return []byte{byte(h >> 24), byte(h >> 16), byte(h >> 8), byte(h)}
}

// writePacket 写入一个完整的 188 字节 TS 包,payload 不足时用自适应字段填充。
func (b *tsBuilder) writePacket(pid uint16, start bool, payload []byte) {
	if len(payload) > TS_PACKET_SIZE-4 {
		panic("payload too large for one ts packet")
	}
	afc := byte(0x01) // 仅含有效负载
	body := payload
	if len(payload) < TS_PACKET_SIZE-4 {
		// 自适应字段:长度字节 + 标志位(0x00,无任何可选字段)+ 0xFF 填充。
		// 按 ISO 13818-1,自适应字段至少 2 字节(adaptation_field_length>=1)。
		afLen := TS_PACKET_SIZE - 4 - len(payload)
		af := make([]byte, afLen)
		af[0] = byte(afLen - 1)
		af[1] = 0x00 // 标志位:所有标志清零
		for i := 2; i < afLen; i++ {
			af[i] = 0xff
		}
		afc = 0x03 // 自适应字段 + 有效负载
		body = append(af, payload...)
	}
	b.data = append(b.data, b.header(pid, start, afc)...)
	b.data = append(b.data, body...)
}

// writePAT 写入指向 pmtPID 的 PAT 包。
func (b *tsBuilder) writePAT(pmtPID uint16) {
	pat := MpegTsPAT{
		TableID:                TABLE_PAS,
		SectionSyntaxIndicator: 1,
		Reserved1:              3,
		SectionLength:          2 + 3 + 4 + 4,
		TransportStreamID:      1,
		Reserved2:              3,
		CurrentNextIndicator:   1,
		LastSectionNumber:      0,
		Program: []MpegTsPATProgram{
			{ProgramNumber: 1, Reserved3: 0x07, ProgramMapPID: pmtPID},
		},
	}
	var buf bytes.Buffer
	if err := WritePAT(&buf, pat); err != nil {
		panic(err)
	}
	payload := buf.Bytes()
	payload = append(payload, util.GetFillBytes(0xff, TS_PACKET_SIZE-4-len(payload))...)
	b.data = append(b.data, b.header(PID_PAT, true, 0x01)...)
	b.data = append(b.data, payload...)
}

// writePMT 写入携带指定 ES 流的 PMT 包。
func (b *tsBuilder) writePMT(pmtPID uint16, streams []MpegTsPmtStream) {
	pmt := MpegTsPMT{
		TableID:                TABLE_TSPMS,
		SectionSyntaxIndicator: 1,
		Reserved1:              3,
		ProgramNumber:          1,
		Reserved2:              3,
		CurrentNextIndicator:   1,
		PcrPID:                 streams[0].ElementaryPID,
		Reserved4:              0x0f,
		Stream:                 streams,
	}
	var buf bytes.Buffer
	if err := WritePMT(&buf, pmt); err != nil {
		panic(err)
	}
	payload := buf.Bytes()
	payload = append(payload, util.GetFillBytes(0xff, TS_PACKET_SIZE-4-len(payload))...)
	b.data = append(b.data, b.header(pmtPID, true, 0x01)...)
	b.data = append(b.data, payload...)
}

// pesStream 描述一个待组装的 PES。
type pesSpec struct {
	pid      uint16
	streamID byte
	pts      uint64
	payload  []byte
}

// writePES 把一个 PES 拆成一个或多个 188 字节 TS 包(首包含 PES 头)。
func (b *tsBuilder) writePES(s pesSpec) {
	// PES 固定头 9 字节:00 00 01 streamID length(2) 0x80 flags hdrDataLen
	hdrDataLen := byte(5) // 仅 PTS
	flags := byte(0x80)   // PTS only
	pesLen := uint16(3 + int(hdrDataLen) + len(s.payload))
	hdr := make([]byte, 0, 9+hdrDataLen)
	hdr = append(hdr, 0x00, 0x00, 0x01, s.streamID, byte(pesLen>>8), byte(pesLen), 0x80, flags, hdrDataLen)
	ptsU40 := util.PutPtsDts(s.pts) | 2<<36
	hdr = append(hdr,
		byte(ptsU40>>32), byte(ptsU40>>24), byte(ptsU40>>16), byte(ptsU40>>8), byte(ptsU40))
	pes := append(hdr, s.payload...)

	first := true
	for len(pes) > 0 {
		chunk := pes
		if len(chunk) > TS_PACKET_SIZE-4 {
			chunk = chunk[:TS_PACKET_SIZE-4]
		}
		b.writePacket(s.pid, first, chunk)
		pes = pes[len(chunk):]
		first = false
	}
}

// ---- 测试辅助 ----

func newTestStream() *MpegTsStream {
	return &MpegTsStream{
		PESBuffer: make(map[uint16]*MpegTsPESPacket),
		PESChan:   make(chan *MpegTsPESPacket, 1024),
	}
}

// drain 非阻塞地取尽 PESChan 中已投递的 PES。
func drain(s *MpegTsStream) []*MpegTsPESPacket {
	var out []*MpegTsPESPacket
	for {
		select {
		case p := <-s.PESChan:
			out = append(out, p)
		default:
			return out
		}
	}
}

// feedMustReturn 保证 Feed 必须在限定时间内返回,避免异常路径让测试永久挂起。
func feedMustReturn(t *testing.T, s *MpegTsStream, r io.Reader) error {
	done := make(chan error, 1)
	go func() { done <- s.Feed(r) }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Feed did not return within 5s: caller may be blocked on PESChan")
		return nil
	}
}

func pmtStreams(videoPID, audioPID uint16) []MpegTsPmtStream {
	return []MpegTsPmtStream{
		{StreamType: STREAM_TYPE_H264, Reserved5: 7, ElementaryPID: videoPID, Reserved6: 0x0f},
		{StreamType: STREAM_TYPE_AAC, Reserved5: 7, ElementaryPID: audioPID, Reserved6: 0x0f},
	}
}

// buildFullStream 构造 PAT + PMT + 若干视频/音频 PES 的完整本地流。
func buildFullStream(pmtPID, videoPID, audioPID uint16, videoPayloads, audioPayloads [][]byte) []byte {
	b := newTSBuilder()
	b.writePAT(pmtPID)
	b.writePMT(pmtPID, pmtStreams(videoPID, audioPID))
	vi, ai := 0, 0
	for vi < len(videoPayloads) || ai < len(audioPayloads) {
		if vi < len(videoPayloads) {
			b.writePES(pesSpec{videoPID, STREAM_ID_VIDEO, uint64(vi * 3600), videoPayloads[vi]})
			vi++
		}
		if ai < len(audioPayloads) {
			b.writePES(pesSpec{audioPID, STREAM_ID_AUDIO, uint64(ai * 1024), audioPayloads[ai]})
			ai++
		}
	}
	return b.data
}

func makePayloads(n, size int, tag byte) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		p := make([]byte, size)
		for j := range p {
			p[j] = tag + byte(i) + byte(j)
		}
		out[i] = p
	}
	return out
}

// ---- 1. 完整流:解析结果与输入一一对应 ----

func TestFeedFullStream(t *testing.T) {
	const pmtPID, videoPID, audioPID = PID_PMT, PID_VIDEO, PID_AUDIO
	videoPayloads := makePayloads(3, 400, 0x10) // 400 字节 > 184,跨多个 TS 包
	audioPayloads := makePayloads(4, 100, 0x50)
	data := buildFullStream(pmtPID, videoPID, audioPID, videoPayloads, audioPayloads)

	s := newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(data)); err != nil {
		t.Fatalf("Feed returned error on full stream: %v", err)
	}
	got := drain(s)

	// 视频 3 个 + 音频 4 个,数量必须一一对应
	if len(got) != len(videoPayloads)+len(audioPayloads) {
		t.Fatalf("PES count mismatch: got %d want %d", len(got), len(videoPayloads)+len(audioPayloads))
	}
	var gotVideo, gotAudio [][]byte
	for _, p := range got {
		if p.Header.StreamID&0xF0 == STREAM_ID_VIDEO {
			gotVideo = append(gotVideo, p.Payload.Bytes())
		} else {
			gotAudio = append(gotAudio, p.Payload.Bytes())
		}
	}
	if len(gotVideo) != len(videoPayloads) || len(gotAudio) != len(audioPayloads) {
		t.Fatalf("track split mismatch: video %d/%d audio %d/%d",
			len(gotVideo), len(videoPayloads), len(gotAudio), len(audioPayloads))
	}
	for i, want := range videoPayloads {
		if !bytes.Equal(gotVideo[i], want) {
			t.Fatalf("video PES %d payload mismatch (len got=%d want=%d)", i, len(gotVideo[i]), len(want))
		}
	}
	for i, want := range audioPayloads {
		if !bytes.Equal(gotAudio[i], want) {
			t.Fatalf("audio PES %d payload mismatch (len got=%d want=%d)", i, len(gotAudio[i]), len(want))
		}
	}
	// 收尾后组装缓冲必须清空
	for pid, p := range s.PESBuffer {
		if p != nil {
			t.Fatalf("PID %d residual buffer not cleared after Feed", pid)
		}
	}
}

// ---- 2. 截断流:完整 PES 投递,残缺半包绝不投递 ----

func TestFeedTruncation(t *testing.T) {
	const pmtPID, videoPID, audioPID = PID_PMT, PID_VIDEO, PID_AUDIO
	videoPayloads := makePayloads(2, 500, 0x20) // 每个 PES 跨多个 TS 包
	audioPayloads := makePayloads(2, 80, 0x60)
	full := buildFullStream(pmtPID, videoPID, audioPID, videoPayloads, audioPayloads)
	totalPES := len(videoPayloads) + len(audioPayloads)

	// 2.1 在任意字节位置截断(覆盖包边界、PES 头中途、PES 负载中途)
	for cut := 0; cut <= len(full); cut++ {
		s := newTestStream()
		if err := feedMustReturn(t, s, bytes.NewReader(full[:cut])); err != nil {
			t.Fatalf("cut=%d Feed error: %v", cut, err)
		}
		got := drain(s)
		// 截断是正常结束路径:投递数量绝不可能超过输入实际包含的完整 PES 数
		if len(got) > totalPES {
			t.Fatalf("cut=%d delivered %d PES, more than %d in input", cut, len(got), totalPES)
		}
		// 每个被投递的 PES 都必须是完整的:负载长度必须与某个输入 PES 完全相等
		for _, p := range got {
			if !isKnownPayload(p.Payload.Bytes(), videoPayloads, audioPayloads) {
				t.Fatalf("cut=%d delivered partial/unknown PES, payload len=%d", cut, p.Payload.Len())
			}
		}
		// 截断结束后不得残留任何半包
		for pid, p := range s.PESBuffer {
			if p != nil {
				t.Fatalf("cut=%d PID %d residual partial PES kept after truncated Feed", cut, pid)
			}
		}
	}

	// 2.2 最后一个 PES 的负载中途被截断:前面完整 PES 照常投递,残缺 PES 不投递
	{
		completeV := makePayloads(1, 300, 0x27)[0] // 完整的视频 PES,跨多个 TS 包
		partialA := makePayloads(1, 300, 0x28)[0]  // 截断的音频 PES,也跨多个 TS 包
		b2 := newTSBuilder()
		b2.writePAT(pmtPID)
		b2.writePMT(pmtPID, pmtStreams(videoPID, audioPID))
		b2.writePES(pesSpec{videoPID, STREAM_ID_VIDEO, 1000, completeV})
		partialStart := len(b2.data)
		b2.writePES(pesSpec{audioPID, STREAM_ID_AUDIO, 2000, partialA})
		// 在残缺音频 PES 的起始包之后、结束之前截断
		cut := partialStart + TS_PACKET_SIZE // 只保留该 PES 的第一个 TS 包
		s2 := newTestStream()
		if err := feedMustReturn(t, s2, bytes.NewReader(b2.data[:cut])); err != nil {
			t.Fatalf("Feed error on mid-PES truncation: %v", err)
		}
		got := drain(s2)
		if len(got) != 1 {
			t.Fatalf("mid-PES truncation: got %d PES want 1 (partial PES must be dropped)", len(got))
		}
		if !bytes.Equal(got[0].Payload.Bytes(), completeV) {
			t.Fatal("mid-PES truncation: complete PES payload mismatch")
		}
		for pid, p := range s2.PESBuffer {
			if p != nil {
				t.Fatalf("mid-PES truncation: PID %d partial PES not cleaned", pid)
			}
		}
	}

	// 2.3 仅剩不足 188 字节的残余:残余字节不得被当成 TS 包,也不得阻塞
	s3 := newTestStream()
	tail := append(append([]byte{}, full...), 0x47, 0x01, 0x02) // 完整流 + 3 字节残余
	if err := feedMustReturn(t, s3, bytes.NewReader(tail)); err != nil {
		t.Fatalf("Feed error with trailing partial packet: %v", err)
	}
	if got := drain(s3); len(got) != totalPES {
		t.Fatalf("trailing partial: got %d PES want %d", len(got), totalPES)
	}
}

func isKnownPayload(got []byte, groups ...[][]byte) bool {
	for _, g := range groups {
		for _, want := range g {
			if bytes.Equal(got, want) {
				return true
			}
		}
	}
	return false
}

// ---- 3. 重复喂入:不重复投递、不拼接上次残留 ----

func TestFeedRepeated(t *testing.T) {
	const pmtPID, videoPID, audioPID = PID_PMT, PID_VIDEO, PID_AUDIO
	videoPayloads := makePayloads(2, 300, 0x30)
	audioPayloads := makePayloads(2, 90, 0x70)
	data := buildFullStream(pmtPID, videoPID, audioPID, videoPayloads, audioPayloads)
	wantCount := len(videoPayloads) + len(audioPayloads)

	// 3.1 同一实例连续两次 Feed 同一段完整数据:两次结果相同且互不重复
	s := newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(data)); err != nil {
		t.Fatalf("first Feed error: %v", err)
	}
	first := drain(s)
	if len(first) != wantCount {
		t.Fatalf("first Feed got %d want %d", len(first), wantCount)
	}
	if err := feedMustReturn(t, s, bytes.NewReader(data)); err != nil {
		t.Fatalf("second Feed error: %v", err)
	}
	second := drain(s)
	if len(second) != wantCount {
		t.Fatalf("second Feed got %d want %d (no re-delivery of first run, no carry-over)",
			len(second), wantCount)
	}
	for i := range first {
		if !bytes.Equal(first[i].Payload.Bytes(), second[i].Payload.Bytes()) {
			t.Fatalf("run %d payload differs between repeated Feeds", i)
		}
		if first[i] == second[i] {
			t.Fatalf("run %d delivered the same packet instance twice", i)
		}
	}

	// 3.2 先喂截断流(制造并清理半包),再喂完整流:完整流结果必须干净
	s = newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(data[:len(data)-TS_PACKET_SIZE-7])); err != nil {
		t.Fatalf("truncated Feed error: %v", err)
	}
	if got := drain(s); len(got) >= wantCount {
		t.Fatalf("truncated Feed unexpectedly delivered %d >= %d", len(got), wantCount)
	}
	if err := feedMustReturn(t, s, bytes.NewReader(data)); err != nil {
		t.Fatalf("full Feed after truncation error: %v", err)
	}
	got := drain(s)
	if len(got) != wantCount {
		t.Fatalf("full Feed after truncation got %d want %d (residue must not be carried over)",
			len(got), wantCount)
	}
	for _, p := range got {
		if !isKnownPayload(p.Payload.Bytes(), videoPayloads, audioPayloads) {
			t.Fatal("full Feed after truncation produced corrupted/merged payload")
		}
	}
}

// ---- 4. 轨道(PMT)变更:旧 PID 残留清理,新 PID 从首个 PES 起始包组装 ----

func TestFeedTrackChange(t *testing.T) {
	const pmtPID = PID_PMT
	const oldVideo, oldAudio = uint16(0x0101), uint16(0x0102)
	const newVideo, newAudio = uint16(0x0201), uint16(0x0202)

	oldVideoPayloads := makePayloads(2, 350, 0x40)
	oldAudioPayloads := makePayloads(1, 80, 0x41)
	newVideoPayloads := makePayloads(2, 350, 0x80)
	newAudioPayloads := makePayloads(1, 80, 0x81)

	// 第一段:旧轨道完整流
	b := newTSBuilder()
	b.writePAT(pmtPID)
	b.writePMT(pmtPID, pmtStreams(oldVideo, oldAudio))
	for i, p := range oldVideoPayloads {
		b.writePES(pesSpec{oldVideo, STREAM_ID_VIDEO, uint64(i * 3600), p})
	}
	for i, p := range oldAudioPayloads {
		b.writePES(pesSpec{oldAudio, STREAM_ID_AUDIO, uint64(i * 1024), p})
	}
	// 第二段:新 PMT(全新 PID 集合)+ 新轨道 PES
	b.writePMT(pmtPID, pmtStreams(newVideo, newAudio))
	for i, p := range newVideoPayloads {
		b.writePES(pesSpec{newVideo, STREAM_ID_VIDEO, uint64((i + 10) * 3600), p})
	}
	for i, p := range newAudioPayloads {
		b.writePES(pesSpec{newAudio, STREAM_ID_AUDIO, uint64((i + 10) * 1024), p})
	}

	s := newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(b.data)); err != nil {
		t.Fatalf("Feed error across PMT change: %v", err)
	}
	got := drain(s)

	wantCount := len(oldVideoPayloads) + len(oldAudioPayloads) +
		len(newVideoPayloads) + len(newAudioPayloads)
	if len(got) != wantCount {
		t.Fatalf("track change: got %d PES want %d", len(got), wantCount)
	}

	oldAll := append(append([][]byte{}, oldVideoPayloads...), oldAudioPayloads...)
	newAll := append(append([][]byte{}, newVideoPayloads...), newAudioPayloads...)
	for i, p := range got {
		pl := p.Payload.Bytes()
		switch {
		case isKnownPayload(pl, oldAll):
			// 旧轨道数据只允许出现在前段
			if i >= len(oldAll) {
				t.Fatalf("old-track payload delivered after PMT change at index %d", i)
			}
		case isKnownPayload(pl, newAll):
			// 新轨道数据只允许出现在后段,且必须从自己的第一个 PES 起始包开始组装
			if i < len(oldAll) {
				t.Fatalf("new-track payload delivered before PMT change at index %d", i)
			}
		default:
			t.Fatalf("PES %d is neither old nor new payload: mixed/corrupted data, len=%d", i, len(pl))
		}
	}

	// PMT 变更后 PESBuffer 的键集合必须等于新 PID 集合,旧 PID 不得残留
	wantPIDs := map[uint16]bool{newVideo: true, newAudio: true}
	if len(s.PESBuffer) != len(wantPIDs) {
		t.Fatalf("PESBuffer size after PMT change = %d want %d", len(s.PESBuffer), len(wantPIDs))
	}
	for pid := range s.PESBuffer {
		if !wantPIDs[pid] {
			t.Fatalf("stale PID 0x%04x remained in PESBuffer after track change", pid)
		}
	}
}

// 4.1 PMT 变更瞬间旧 PID 有半包:残缺半包必须丢弃,不得混入新轨道
func TestFeedTrackChangeDropsPartial(t *testing.T) {
	const pmtPID = PID_PMT
	const oldVideo, newVideo = uint16(0x0110), uint16(0x0210)

	b := newTSBuilder()
	b.writePAT(pmtPID)
	b.writePMT(pmtPID, []MpegTsPmtStream{
		{StreamType: STREAM_TYPE_H264, Reserved5: 7, ElementaryPID: oldVideo, Reserved6: 0x0f},
	})
	// 一个跨多包的大 PES,只写它的前两个 TS 包(半包),然后立刻换 PMT
	fullPES := makePayloads(1, 500, 0x90)[0]
	spec := pesSpec{oldVideo, STREAM_ID_VIDEO, 1234, fullPES}
	hdrDataLen := byte(5)
	pesLen := uint16(3 + int(hdrDataLen) + len(fullPES))
	hdr := []byte{0x00, 0x00, 0x01, spec.streamID, byte(pesLen >> 8), byte(pesLen), 0x80, 0x80, hdrDataLen}
	ptsU40 := util.PutPtsDts(spec.pts) | 2<<36
	hdr = append(hdr, byte(ptsU40>>32), byte(ptsU40>>24), byte(ptsU40>>16), byte(ptsU40>>8), byte(ptsU40))
	pes := append(hdr, fullPES...)
	b.writePacket(oldVideo, true, pes[:TS_PACKET_SIZE-4])                      // 起始包
	b.writePacket(oldVideo, false, pes[TS_PACKET_SIZE-4:2*(TS_PACKET_SIZE-4)]) // 一个续包,仍未结束

	// 新 PMT 只含新 PID
	newPES := makePayloads(1, 120, 0xa0)[0]
	b.writePMT(pmtPID, []MpegTsPmtStream{
		{StreamType: STREAM_TYPE_H264, Reserved5: 7, ElementaryPID: newVideo, Reserved6: 0x0f},
	})
	b.writePES(pesSpec{newVideo, STREAM_ID_VIDEO, 5678, newPES})

	s := newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(b.data)); err != nil {
		t.Fatalf("Feed error: %v", err)
	}
	got := drain(s)
	// 旧 PID 的半包被丢弃,只投递新轨道的完整 PES
	if len(got) != 1 {
		t.Fatalf("got %d PES want 1 (stale partial must be dropped)", len(got))
	}
	if !bytes.Equal(got[0].Payload.Bytes(), newPES) {
		t.Fatal("new-track PES payload contains data mixed from the old partial PES")
	}
}

// ---- 5. 并发读写:喂入与读取并发进行,无数据竞争、不错序、不永久阻塞 ----

func TestFeedConcurrentReadWrite(t *testing.T) {
	const pmtPID, videoPID, audioPID = PID_PMT, PID_VIDEO, PID_AUDIO
	videoPayloads := makePayloads(5, 400, 0xb0)
	audioPayloads := makePayloads(5, 100, 0xb1)
	data := buildFullStream(pmtPID, videoPID, audioPID, videoPayloads, audioPayloads)
	wantCount := len(videoPayloads) + len(audioPayloads)

	// 小缓冲通道强制 Feed 与读取 goroutine 频繁交错
	s := &MpegTsStream{
		PESBuffer: make(map[uint16]*MpegTsPESPacket),
		PESChan:   make(chan *MpegTsPESPacket, 2),
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var got []*MpegTsPESPacket
	wg.Add(1)
	go func() { // 消费者:喂入的同时持续读取
		defer wg.Done()
		for p := range s.PESChan {
			mu.Lock()
			got = append(got, p)
			mu.Unlock()
		}
	}()
	if err := feedMustReturn(t, s, bytes.NewReader(data)); err != nil {
		t.Fatalf("concurrent Feed error: %v", err)
	}
	// Feed 正常返回后,通道中剩余数据仍可被消费者取尽,随后由调用方关闭通道结束读取
	close(s.PESChan)
	wg.Wait()

	if len(got) != wantCount {
		t.Fatalf("concurrent: got %d PES want %d", len(got), wantCount)
	}
	for _, p := range got {
		if !isKnownPayload(p.Payload.Bytes(), videoPayloads, audioPayloads) {
			t.Fatal("concurrent: corrupted PES payload observed")
		}
	}
	// 同一 PID 内 PTS 必须严格递增,验证不错序
	lastPTS := map[uint16]uint64{}
	for _, p := range got {
		var pid uint16
		if p.Header.StreamID&0xF0 == STREAM_ID_VIDEO {
			pid = videoPID
		} else {
			pid = audioPID
		}
		if last, ok := lastPTS[pid]; ok && p.Header.Pts < last {
			t.Fatalf("PID 0x%04x PES delivered out of order: %d < %d", pid, p.Header.Pts, last)
		}
		lastPTS[pid] = p.Header.Pts
	}
}

// 5.1 多个 goroutine 并发 Feed 同一实例:互斥锁串行化,总量与内容仍然正确
func TestFeedConcurrentFeeds(t *testing.T) {
	const pmtPID, videoPID, audioPID = PID_PMT, PID_VIDEO, PID_AUDIO
	videoPayloads := makePayloads(2, 200, 0xc0)
	audioPayloads := makePayloads(2, 80, 0xc1)
	data := buildFullStream(pmtPID, videoPID, audioPID, videoPayloads, audioPayloads)
	wantPerRun := len(videoPayloads) + len(audioPayloads)

	s := &MpegTsStream{
		PESBuffer: make(map[uint16]*MpegTsPESPacket),
		PESChan:   make(chan *MpegTsPESPacket, 256),
	}
	const runs = 4
	var wg sync.WaitGroup
	for i := 0; i < runs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Feed(bytes.NewReader(data)); err != nil {
				t.Errorf("concurrent Feed error: %v", err)
			}
		}()
	}
	wg.Wait()
	got := drain(s)
	if len(got) != runs*wantPerRun {
		t.Fatalf("concurrent Feeds: got %d PES want %d", len(got), runs*wantPerRun)
	}
	for _, p := range got {
		if !isKnownPayload(p.Payload.Bytes(), videoPayloads, audioPayloads) {
			t.Fatal("concurrent Feeds: corrupted PES payload observed")
		}
	}
}

// ---- 6. EOF/边界作为正常结束路径,不永久阻塞 ----

func TestFeedEOFPaths(t *testing.T) {
	// 空输入:立即正常返回
	s := newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(nil)); err != nil {
		t.Fatalf("empty Feed error: %v", err)
	}
	if got := drain(s); len(got) != 0 {
		t.Fatalf("empty Feed delivered %d PES want 0", len(got))
	}

	// 只有 PAT/PMT、没有任何 PES:正常返回且无投递
	const pmtPID, videoPID, audioPID = PID_PMT, PID_VIDEO, PID_AUDIO
	b := newTSBuilder()
	b.writePAT(pmtPID)
	b.writePMT(pmtPID, pmtStreams(videoPID, audioPID))
	s = newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(b.data)); err != nil {
		t.Fatalf("PSI-only Feed error: %v", err)
	}
	if got := drain(s); len(got) != 0 {
		t.Fatalf("PSI-only Feed delivered %d PES want 0", len(got))
	}

	// PESChan 未初始化(nil)时也不得阻塞或 panic
	s2 := &MpegTsStream{PESBuffer: map[uint16]*MpegTsPESPacket{}}
	if err := feedMustReturn(t, s2, bytes.NewReader(b.data)); err != nil {
		t.Fatalf("nil-channel Feed error: %v", err)
	}
}

// ---- 7. 自适应字段包与未知 PID 不应干扰组装 ----

func TestFeedAdaptationAndUnknownPID(t *testing.T) {
	const pmtPID, videoPID, audioPID, unknownPID = PID_PMT, PID_VIDEO, PID_AUDIO, uint16(0x0300)
	payload := makePayloads(1, 260, 0xd0)[0]

	b := newTSBuilder()
	b.writePAT(pmtPID)
	b.writePMT(pmtPID, pmtStreams(videoPID, audioPID))
	// 未知 PID 的包(PMT 中不存在),必须被忽略
	b.writePacket(unknownPID, true, []byte{0xde, 0xad, 0xbe, 0xef})
	// 仅含自适应字段、无有效负载的包,必须被安全跳过
	b.data = append(b.data, b.header(videoPID, false, 0x02)...)
	b.data = append(b.data, make([]byte, TS_PACKET_SIZE-4)...) // 自适应字段全 0
	b.writePES(pesSpec{videoPID, STREAM_ID_VIDEO, 999, payload})

	s := newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(b.data)); err != nil {
		t.Fatalf("Feed error: %v", err)
	}
	got := drain(s)
	if len(got) != 1 {
		t.Fatalf("got %d PES want 1", len(got))
	}
	if !bytes.Equal(got[0].Payload.Bytes(), payload) {
		t.Fatal("PES payload corrupted by adaptation/unknown packets")
	}
}

// ---- 8. 收尾投递顺序确定(PID 升序) ----

func TestFeedFlushOrder(t *testing.T) {
	const pmtPID, videoPID, audioPID = PID_PMT, PID_VIDEO, PID_AUDIO
	// 每个 PES 只占一个 TS 包,且不出现下一个起始包,迫使它们都在 flush 时投递
	smallV := makePayloads(1, 50, 0xe0)[0]
	smallA := makePayloads(1, 50, 0xe1)[0]
	b := newTSBuilder()
	b.writePAT(pmtPID)
	b.writePMT(pmtPID, pmtStreams(videoPID, audioPID))
	b.writePES(pesSpec{videoPID, STREAM_ID_VIDEO, 100, smallV})
	b.writePES(pesSpec{audioPID, STREAM_ID_AUDIO, 200, smallA})

	s := newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(b.data)); err != nil {
		t.Fatalf("Feed error: %v", err)
	}
	got := drain(s)
	if len(got) != 2 {
		t.Fatalf("got %d want 2", len(got))
	}
	pids := []uint16{
		map[bool]uint16{true: videoPID, false: audioPID}[got[0].Header.StreamID&0xF0 == STREAM_ID_VIDEO],
		map[bool]uint16{true: videoPID, false: audioPID}[got[1].Header.StreamID&0xF0 == STREAM_ID_VIDEO],
	}
	if !sort.SliceIsSorted(pids, func(i, j int) bool { return pids[i] < pids[j] }) {
		t.Fatalf("flush order not sorted by PID: %v", pids)
	}
}

// ---- 9. 使用包内生产侧的 PAT/PMT 写出工具构造真实格式流,确认完整流解析不变 ----

func TestFeedProductionFormatStream(t *testing.T) {
	// 生产侧工具产出的 PAT(DefaultPATPacket,PMT PID=0x0100)与 PMT
	// (WritePMTPacket,视频 PID=0x0101、音频 PID=0x0102)
	var pmtBuf bytes.Buffer
	WritePMTPacket(&pmtBuf, 7 /*H264*/, 0x0A /*AAC*/)
	head := append(append([]byte{}, DefaultPATPacket...), pmtBuf.Bytes()...)

	videoPayloads := makePayloads(3, 500, 0xf0) // 大 PES,覆盖自适应字段填充路径
	audioPayloads := makePayloads(3, 120, 0xf1)
	b := newTSBuilder()
	b.data = append(b.data, head...)
	for i, p := range videoPayloads {
		b.writePES(pesSpec{PID_VIDEO, STREAM_ID_VIDEO, uint64(i * 3600), p})
	}
	for i, p := range audioPayloads {
		b.writePES(pesSpec{PID_AUDIO, STREAM_ID_AUDIO, uint64(i * 1024), p})
	}

	s := newTestStream()
	if err := feedMustReturn(t, s, bytes.NewReader(b.data)); err != nil {
		t.Fatalf("production-format Feed error: %v", err)
	}
	got := drain(s)
	want := len(videoPayloads) + len(audioPayloads)
	if len(got) != want {
		t.Fatalf("production-format: got %d PES want %d", len(got), want)
	}
	// 解析出的 PMT 必须与生产侧写入的流表 PID 一致
	streams := s.PMTStream()
	if len(streams) != 2 {
		t.Fatalf("production-format PMT streams = %d want 2", len(streams))
	}
	gotPIDs := map[uint16]bool{}
	for _, st := range streams {
		gotPIDs[st.ElementaryPID] = true
	}
	if !gotPIDs[PID_VIDEO] || !gotPIDs[PID_AUDIO] {
		t.Fatalf("production-format PMT PIDs mismatch: %v", gotPIDs)
	}
	for _, p := range got {
		if !isKnownPayload(p.Payload.Bytes(), videoPayloads, audioPayloads) {
			t.Fatal("production-format: corrupted PES payload observed")
		}
	}
}
