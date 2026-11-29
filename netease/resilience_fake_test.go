package netease

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/utils"
)

// ---------------------------------------------------------------------------
// 本地可自造样例：用可注入的 post 替换真实网络，覆盖歌单分批失败、音质探测、
// 缓存归属与过期等场景。所有用例都只依赖进程内状态，不访问网易云接口。
// ---------------------------------------------------------------------------

const (
	neteaseTestCookieA = "MUSIC_U=account-a"
	neteaseTestCookieB = "MUSIC_U=account-b"
	eapiTestKey        = "e82ckenh8dichen8"
	eapiTestSeparator  = "-36cd479b6b5-"
)

type neteaseFakeResponse struct {
	body []byte
	err  error
}

type neteaseFakeCall struct {
	url    string
	cookie string
	form   url.Values
}

// neteaseFakeServer 是一个按 URL 路由的进程内假接口。
type neteaseFakeServer struct {
	mu      sync.Mutex
	routes  map[string]func(call neteaseFakeCall) neteaseFakeResponse
	calls   map[string]int
	cookies map[string][]string
}

func newNeteaseFakeServer(t *testing.T) *neteaseFakeServer {
	t.Helper()
	return &neteaseFakeServer{
		routes:  make(map[string]func(call neteaseFakeCall) neteaseFakeResponse),
		calls:   make(map[string]int),
		cookies: make(map[string][]string),
	}
}

func (f *neteaseFakeServer) handle(api string, fn func(call neteaseFakeCall) neteaseFakeResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[api] = fn
}

func (f *neteaseFakeServer) callCount(api string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[api]
}

// post 与 utils.Post 签名一致，作为实例的可注入请求函数。
func (f *neteaseFakeServer) post(rawURL string, body io.Reader, opts ...utils.RequestOption) ([]byte, error) {
	call := neteaseFakeCall{url: rawURL, form: url.Values{}}
	if body != nil {
		raw, _ := io.ReadAll(body)
		if vals, err := url.ParseQuery(string(raw)); err == nil {
			call.form = vals
		}
	}
	req := httptest.NewRequest("POST", rawURL, nil)
	for _, opt := range opts {
		opt(req)
	}
	call.cookie = req.Header.Get("Cookie")

	f.mu.Lock()
	f.calls[rawURL]++
	f.cookies[rawURL] = append(f.cookies[rawURL], call.cookie)
	handler := f.routes[rawURL]
	f.mu.Unlock()

	if handler == nil {
		return nil, fmt.Errorf("unexpected netease api call: %s", rawURL)
	}
	resp := handler(call)
	return resp.body, resp.err
}

func newFakeNetease(t *testing.T, cookie string, server *neteaseFakeServer) *Netease {
	t.Helper()
	resetNeteaseCaches()
	t.Cleanup(resetNeteaseCaches)
	n := New(cookie)
	n.post = server.post
	n.now = func() time.Time { return time.Now() }
	return n
}

// resetNeteaseCaches 清空进程级共享缓存，保证用例互不影响。
func resetNeteaseCaches() {
	downloadURLCache.Lock()
	downloadURLCache.items = make(map[string]cachedDownloadURL)
	downloadURLCache.Unlock()

	vipStatusCache.Lock()
	vipStatusCache.items = make(map[string]cachedVIPStatus)
	vipStatusCache.Unlock()
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fake body: %v", err)
	}
	return data
}

// playlistDetailBody 造一个含 count 个 trackId 的歌单详情响应。
func playlistDetailBody(t *testing.T, count int) []byte {
	t.Helper()
	trackIDs := make([]map[string]int64, 0, count)
	for i := 1; i <= count; i++ {
		trackIDs = append(trackIDs, map[string]int64{"id": int64(1000 + i)})
	}
	return mustJSON(t, map[string]any{
		"code": 200,
		"playlist": map[string]any{
			"id":         7507256008,
			"name":       "fake playlist",
			"trackCount": count,
			"trackIds":   trackIDs,
		},
	})
}

// songDetailBody 造 count 首从 startID 递增的歌曲详情响应。
func songDetailBody(t *testing.T, startID, count int) []byte {
	t.Helper()
	songs := make([]map[string]any, 0, count)
	for i := 0; i < count; i++ {
		id := startID + i
		songs = append(songs, map[string]any{
			"id":   id,
			"name": fmt.Sprintf("song-%d", id),
			"ar":   []map[string]string{{"name": "artist"}},
			"al":   map[string]string{"name": "album", "picUrl": "https://example.com/cover.jpg"},
			"dt":   180000,
		})
	}
	return mustJSON(t, map[string]any{"code": 200, "songs": songs})
}

// eapiPayload 解出 eapi 请求 payload（JSON）。
func eapiPayload(t *testing.T, form url.Values) map[string]any {
	t.Helper()
	params := form.Get("params")
	cipherBytes, err := hex.DecodeString(params)
	if err != nil {
		t.Fatalf("hex decode eapi params: %v", err)
	}
	plain, err := aesECBDecrypt([]byte(eapiTestKey), cipherBytes)
	if err != nil {
		t.Fatalf("decrypt eapi params: %v", err)
	}
	parts := strings.Split(string(pkcs7Unpad(plain)), eapiTestSeparator)
	if len(parts) != 3 {
		t.Fatalf("unexpected eapi envelope: %q", parts)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(parts[1]), &payload); err != nil {
		t.Fatalf("unmarshal eapi payload: %v", err)
	}
	return payload
}

// eapiRequest 从 eapi 请求里取出歌曲 ID 与请求档位。
func eapiSongAndLevel(t *testing.T, form url.Values) (int64, string) {
	t.Helper()
	payload := eapiPayload(t, form)
	level, _ := payload["level"].(string)
	ids, _ := payload["ids"].([]any)
	if len(ids) == 0 {
		t.Fatalf("eapi payload has no ids: %v", payload)
	}
	idFloat, ok := ids[0].(float64)
	if !ok {
		t.Fatalf("eapi payload id is not a number: %v", ids[0])
	}
	return int64(idFloat), level
}

// downloadURLBody 造一个成功的 eapi 下载地址响应。
func downloadURLBody(t *testing.T, url, level string) []byte {
	t.Helper()
	ext := "flac"
	bitrate := 900000
	switch level {
	case "standard":
		ext, bitrate = "mp3", 128000
	case "higher":
		ext, bitrate = "mp3", 192000
	case "exhigh":
		ext, bitrate = "mp3", 320000
	}
	return mustJSON(t, map[string]any{
		"code": 200,
		"data": []map[string]any{{
			"url":        url,
			"code":       200,
			"type":       ext,
			"br":         bitrate,
			"level":      level,
			"encodeType": ext,
		}},
	})
}

func searchBody(t *testing.T, ids ...int) []byte {
	t.Helper()
	songs := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		songs = append(songs, map[string]any{
			"id":   id,
			"name": fmt.Sprintf("probe-%d", id),
			"ar":   []map[string]string{{"name": "artist"}},
			"al":   map[string]string{"name": "album", "picUrl": "https://example.com/cover.jpg"},
			"dt":   180000,
			"privilege": map[string]int{
				"fl": 320000,
			},
			"h": map[string]int{"size": 10000000},
			"m": map[string]int{"size": 6000000},
			"l": map[string]int{"size": 4000000},
		})
	}
	return mustJSON(t, map[string]any{
		"code":   200,
		"result": map[string]any{"songs": songs},
	})
}

// ---------------------------------------------------------------------------
// 歌单分批
// ---------------------------------------------------------------------------

func TestPlaylistDetailPartialBatchFailureReturnsError(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	const total = 1200 // 三批：500 / 500 / 200
	server.handle(PlaylistAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: playlistDetailBody(t, total)}
	})
	server.handle(DetailAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{err: errors.New("injected detail failure")}
	})

	songs, err := n.GetPlaylistSongs("7507256008")
	if err == nil {
		t.Fatal("GetPlaylistSongs returned nil error when every batch failed")
	}
	if songs != nil {
		t.Fatalf("GetPlaylistSongs returned %d songs alongside failure; want no partial result", len(songs))
	}
	if !strings.Contains(err.Error(), "batch") {
		t.Fatalf("error does not identify the failed batch: %v", err)
	}
	if got, want := server.callCount(DetailAPI), neteaseSongDetailMaxAttempts; got != want {
		t.Fatalf("detail attempts = %d, want %d (bounded retry)", got, want)
	}
}

func TestPlaylistDetailSecondBatchFailureReturnsErrorWithoutHalfList(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	const total = 1200
	server.handle(PlaylistAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: playlistDetailBody(t, total)}
	})

	var mu sync.Mutex
	calls := 0
	server.handle(DetailAPI, func(neteaseFakeCall) neteaseFakeResponse {
		mu.Lock()
		calls++
		index := calls
		mu.Unlock()
		// 第一批成功，第二批持续失败，第三批不应被请求。
		if index == 1 {
			return neteaseFakeResponse{body: songDetailBody(t, 1001, 500)}
		}
		return neteaseFakeResponse{err: errors.New("injected second batch failure")}
	})

	songs, err := n.GetPlaylistSongs("7507256008")
	if err == nil {
		t.Fatal("GetPlaylistSongs returned nil error; half a playlist must not be reported as complete")
	}
	if songs != nil {
		t.Fatalf("GetPlaylistSongs returned %d songs alongside failure; want none", len(songs))
	}
	if calls > 1+neteaseSongDetailMaxAttempts {
		t.Fatalf("detail calls = %d, want at most %d (stop after failed batch)", calls, 1+neteaseSongDetailMaxAttempts)
	}
}

func TestPlaylistDetailRetryRecoversTransientFailure(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	const total = 1200
	server.handle(PlaylistAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: playlistDetailBody(t, total)}
	})

	var mu sync.Mutex
	calls := 0
	server.handle(DetailAPI, func(neteaseFakeCall) neteaseFakeResponse {
		mu.Lock()
		calls++
		index := calls
		mu.Unlock()
		if index == 1 {
			return neteaseFakeResponse{err: errors.New("transient detail failure")}
		}
		switch index {
		case 2:
			return neteaseFakeResponse{body: songDetailBody(t, 1001, 500)}
		case 3:
			return neteaseFakeResponse{body: songDetailBody(t, 1501, 500)}
		default:
			return neteaseFakeResponse{body: songDetailBody(t, 2001, 200)}
		}
	})

	songs, err := n.GetPlaylistSongs("7507256008")
	if err != nil {
		t.Fatalf("GetPlaylistSongs failed after transient retry: %v", err)
	}
	if len(songs) != total {
		t.Fatalf("GetPlaylistSongs returned %d songs, want %d", len(songs), total)
	}
	if calls != 4 {
		t.Fatalf("detail calls = %d, want 4 (one retry + three successful batches)", calls)
	}
}

func TestPlaylistDetailCompleteBaseline(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	const total = 1200
	server.handle(PlaylistAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: playlistDetailBody(t, total)}
	})

	var mu sync.Mutex
	calls := 0
	server.handle(DetailAPI, func(neteaseFakeCall) neteaseFakeResponse {
		mu.Lock()
		calls++
		index := calls
		mu.Unlock()
		switch index {
		case 1:
			return neteaseFakeResponse{body: songDetailBody(t, 1001, 500)}
		case 2:
			return neteaseFakeResponse{body: songDetailBody(t, 1501, 500)}
		default:
			return neteaseFakeResponse{body: songDetailBody(t, 2001, 200)}
		}
	})

	playlist, songs, err := n.ParsePlaylist("https://music.163.com/#/playlist?id=7507256008")
	if err != nil {
		t.Fatalf("ParsePlaylist failed: %v", err)
	}
	if playlist == nil || playlist.ID != "7507256008" {
		t.Fatalf("ParsePlaylist returned unexpected playlist: %#v", playlist)
	}
	if len(songs) != total {
		t.Fatalf("ParsePlaylist returned %d songs, want %d", len(songs), total)
	}
	if calls != 3 {
		t.Fatalf("detail calls = %d, want 3 (no retries needed)", calls)
	}
}

// ---------------------------------------------------------------------------
// 音质探测：固定探测曲、搜索兜底、阶梯判定
// ---------------------------------------------------------------------------

// levelRank 是测试用的档位高低表（越大越高）。
func levelRank(level string) int {
	switch level {
	case "jymaster":
		return 9
	case "sky", "jyeffect":
		return 8
	case "vivid":
		return 7
	case "dolby":
		return 6
	case "hires":
		return 5
	case "lossless":
		return 4
	case "exhigh":
		return 3
	case "higher":
		return 2
	case "standard":
		return 1
	default:
		return 0
	}
}

// qualityOptionValues 把档位选项转成可比较的字符串列表。
func qualityOptionValues(options []model.AudioQualityOption) []string {
	values := make([]string, 0, len(options))
	for _, option := range options {
		values = append(values, string(option.Value))
	}
	return values
}

func assertQualityValues(t *testing.T, got []model.AudioQualityOption, want ...string) {
	t.Helper()
	values := qualityOptionValues(got)
	if len(values) != len(want) {
		t.Fatalf("quality options = %v, want %v", values, want)
	}
	for i := range want {
		if values[i] != want[i] {
			t.Fatalf("quality options = %v, want %v", values, want)
		}
	}
}

func TestQualityProbeBaselineFixedSong(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		songID, level := eapiSongAndLevel(t, call.form)
		if songID == 496869422 && levelRank(level) <= levelRank("lossless") {
			return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/"+level+".flac", level)}
		}
		return neteaseFakeResponse{err: errors.New("unavailable")}
	})

	options, err := n.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("AvailableQualityOptions failed: %v", err)
	}
	assertQualityValues(t, options,
		string(model.AudioQualityLossless),
		string(model.AudioQualityHigh),
		string(model.AudioQualityHigher),
		string(model.AudioQualityStandard),
	)
	if server.callCount(SearchAPI) != 0 {
		t.Fatalf("search fallback should not run when the fixed probe succeeds")
	}
}

func TestQualityProbeFixedSongFailsFallsBackToSearch(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(SearchAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: searchBody(t, 2001, 2002, 2003, 2004)}
	})
	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		songID, level := eapiSongAndLevel(t, call.form)
		if songID == 496869422 {
			return neteaseFakeResponse{err: errors.New("fixed probe song rejected")}
		}
		if levelRank(level) <= levelRank("exhigh") {
			return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/"+level+".mp3", level)}
		}
		return neteaseFakeResponse{err: errors.New("unavailable")}
	})

	options, err := n.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("AvailableQualityOptions failed on fallback path: %v", err)
	}
	assertQualityValues(t, options,
		string(model.AudioQualityHigh),
		string(model.AudioQualityHigher),
		string(model.AudioQualityStandard),
	)
	if server.callCount(SearchAPI) != 1 {
		t.Fatalf("search fallback calls = %d, want 1", server.callCount(SearchAPI))
	}
}

func TestQualityProbeSingleSongRejectionDoesNotDropLadder(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(SearchAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: searchBody(t, 2001, 2002)}
	})
	// 固定探测曲全档失败；搜索到的第一首歌对所有档位都临时拒绝；第二首歌
	// 只有标准音质可用。最终结果必须包含标准音质，而不是整条阶梯误判为空。
	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		songID, level := eapiSongAndLevel(t, call.form)
		switch songID {
		case 2002:
			if level == "standard" {
				return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/standard.mp3", level)}
			}
		}
		return neteaseFakeResponse{err: errors.New("temporarily rejected")}
	})

	options, err := n.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("AvailableQualityOptions failed: %v", err)
	}
	assertQualityValues(t, options, string(model.AudioQualityStandard))
}

// ---------------------------------------------------------------------------
// Cookie 切换后的缓存归属
// ---------------------------------------------------------------------------

func TestQualityProbeCacheNotReusedAcrossCookieChange(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		_, level := eapiSongAndLevel(t, call.form)
		if strings.Contains(call.cookie, "account-a") {
			if levelRank(level) <= levelRank("lossless") {
				return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/a.flac", level)}
			}
			return neteaseFakeResponse{err: errors.New("unavailable")}
		}
		if level == "standard" {
			return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/b.mp3", level)}
		}
		return neteaseFakeResponse{err: errors.New("unavailable")}
	})

	first, err := n.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("first AvailableQualityOptions failed: %v", err)
	}
	if len(first) != 4 {
		t.Fatalf("account A options = %v, want the lossless ladder", qualityOptionValues(first))
	}

	n.SetCookie(neteaseTestCookieB)

	second, err := n.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("second AvailableQualityOptions failed: %v", err)
	}
	assertQualityValues(t, second, string(model.AudioQualityStandard))
	if server.callCount(DownloadEAPI) <= len(first) {
		t.Fatalf("expected a fresh probe after cookie switch, DownloadEAPI calls = %d", server.callCount(DownloadEAPI))
	}
}

func TestDownloadURLCacheNotReusedAcrossCookieChange(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		_, level := eapiSongAndLevel(t, call.form)
		if strings.Contains(call.cookie, "account-a") {
			return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/a-"+level+".flac", level)}
		}
		return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/b-"+level+".flac", level)}
	})

	song := &model.Song{Source: "netease", ID: "42"}
	urlA, err := n.GetDownloadURLWithQuality(song, string(model.AudioQualityLossless))
	if err != nil {
		t.Fatalf("account A download failed: %v", err)
	}
	if !strings.Contains(urlA, "a-") {
		t.Fatalf("account A url = %q", urlA)
	}

	n.SetCookie(neteaseTestCookieB)
	urlB, err := n.GetDownloadURLWithQuality(song, string(model.AudioQualityLossless))
	if err != nil {
		t.Fatalf("account B download failed: %v", err)
	}
	if strings.Contains(urlB, "a-") || !strings.Contains(urlB, "b-") {
		t.Fatalf("account B reused account A cached url: %q", urlB)
	}
	if server.callCount(DownloadEAPI) < 2 {
		t.Fatalf("expected a fresh request per account, DownloadEAPI calls = %d", server.callCount(DownloadEAPI))
	}
}

// ---------------------------------------------------------------------------
// 缓存过期
// ---------------------------------------------------------------------------

func TestQualityCacheExpiresAndReprobes(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	n.now = func() time.Time { return now }

	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		_, level := eapiSongAndLevel(t, call.form)
		if level == "standard" {
			return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/standard.mp3", level)}
		}
		return neteaseFakeResponse{err: errors.New("unavailable")}
	})

	first, err := n.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("first AvailableQualityOptions failed: %v", err)
	}
	assertQualityValues(t, first, string(model.AudioQualityStandard))
	callsAfterFirst := server.callCount(DownloadEAPI)
	if callsAfterFirst == 0 {
		t.Fatal("first probe did not hit the network")
	}

	// 缓存未过期：直接复用，不再请求。
	if _, err := n.AvailableQualityOptions(); err != nil {
		t.Fatalf("cached AvailableQualityOptions failed: %v", err)
	}
	if got := server.callCount(DownloadEAPI); got != callsAfterFirst {
		t.Fatalf("cache hit should not hit network: calls = %d, want %d", got, callsAfterFirst)
	}

	// 超过 TTL：必须重新走真实请求。
	now = now.Add(availableQualityCacheTTL + time.Minute)
	if _, err := n.AvailableQualityOptions(); err != nil {
		t.Fatalf("expired AvailableQualityOptions failed: %v", err)
	}
	if got := server.callCount(DownloadEAPI); got <= callsAfterFirst {
		t.Fatalf("expired cache should re-probe: calls = %d, want > %d", got, callsAfterFirst)
	}
}

func TestDownloadURLCacheExpiresAndRefetches(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	n.now = func() time.Time { return now }

	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		_, level := eapiSongAndLevel(t, call.form)
		return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/"+level+".flac", level)}
	})

	song := &model.Song{Source: "netease", ID: "43"}
	if _, err := n.GetDownloadURLWithQuality(song, string(model.AudioQualityLossless)); err != nil {
		t.Fatalf("first download failed: %v", err)
	}
	firstCalls := server.callCount(DownloadEAPI)

	if _, err := n.GetDownloadURLWithQuality(song, string(model.AudioQualityLossless)); err != nil {
		t.Fatalf("cached download failed: %v", err)
	}
	if got := server.callCount(DownloadEAPI); got != firstCalls {
		t.Fatalf("cache hit should not hit network: calls = %d, want %d", got, firstCalls)
	}

	now = now.Add(downloadURLCacheTTL + time.Minute)
	if _, err := n.GetDownloadURLWithQuality(song, string(model.AudioQualityLossless)); err != nil {
		t.Fatalf("expired download failed: %v", err)
	}
	if got := server.callCount(DownloadEAPI); got <= firstCalls {
		t.Fatalf("expired cache should refetch: calls = %d, want > %d", got, firstCalls)
	}
}

// ---------------------------------------------------------------------------
// 并发：切换 Cookie 与同实例缓存读写
// ---------------------------------------------------------------------------

func TestConcurrentCookieSwitchDoesNotLeakDownloadURLCache(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		_, level := eapiSongAndLevel(t, call.form)
		if strings.Contains(call.cookie, "account-a") {
			once.Do(func() { close(started) })
			<-release
			return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/a-"+level+".flac", level)}
		}
		return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/b-"+level+".flac", level)}
	})

	songA := &model.Song{Source: "netease", ID: "77"}
	resultA := make(chan string, 1)
	go func() {
		url, err := n.GetDownloadURLWithQuality(songA, string(model.AudioQualityLossless))
		if err != nil {
			resultA <- "error: " + err.Error()
			return
		}
		resultA <- url
	}()

	<-started
	n.SetCookie(neteaseTestCookieB)
	close(release)

	gotA := <-resultA
	if !strings.Contains(gotA, "a-") {
		t.Fatalf("in-flight account A request returned %q, want its own url", gotA)
	}

	songB := &model.Song{Source: "netease", ID: "77"}
	urlB, err := n.GetDownloadURLWithQuality(songB, string(model.AudioQualityLossless))
	if err != nil {
		t.Fatalf("account B download failed: %v", err)
	}
	if strings.Contains(urlB, "a-") || !strings.Contains(urlB, "b-") {
		t.Fatalf("account B read account A cache: %q", urlB)
	}
}

func TestConcurrentCookieSwitchDoesNotOverwriteQualityCache(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		_, level := eapiSongAndLevel(t, call.form)
		if strings.Contains(call.cookie, "account-a") {
			once.Do(func() { close(started) })
			<-release
			if levelRank(level) <= levelRank("lossless") {
				return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/a.flac", level)}
			}
			return neteaseFakeResponse{err: errors.New("unavailable")}
		}
		if level == "standard" {
			return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/b.mp3", level)}
		}
		return neteaseFakeResponse{err: errors.New("unavailable")}
	})

	type probeResult struct {
		options []model.AudioQualityOption
		err     error
	}
	resultA := make(chan probeResult, 1)
	go func() {
		options, err := n.AvailableQualityOptions()
		resultA <- probeResult{options: options, err: err}
	}()

	<-started
	n.SetCookie(neteaseTestCookieB)
	close(release)

	gotA := <-resultA
	if gotA.err != nil {
		t.Fatalf("in-flight account A probe failed: %v", gotA.err)
	}
	if len(gotA.options) != 4 {
		t.Fatalf("account A options = %v, want the lossless ladder", qualityOptionValues(gotA.options))
	}

	// 账号 B 的探测结果不能被账号 A 的迟到结果污染。
	optionsB, err := n.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("account B probe failed: %v", err)
	}
	assertQualityValues(t, optionsB, string(model.AudioQualityStandard))
}

func TestConcurrentSameAccountCacheAccess(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		_, level := eapiSongAndLevel(t, call.form)
		prefix := "a"
		if strings.Contains(call.cookie, "account-b") {
			prefix = "b"
		}
		return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/"+prefix+"-"+level+".flac", level)}
	})

	// 多个 goroutine 同时读写同一实例与进程级缓存，配合 -race 检查竞态；同时
	// 反复切换 Cookie，验证每次请求拿到的地址都属于请求发起时快照的账号。
	var wg sync.WaitGroup
	accounts := []string{neteaseTestCookieA, neteaseTestCookieB}
	results := make(chan string, 64)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			cookie := accounts[index%len(accounts)]
			n.SetCookie(cookie)
			song := &model.Song{Source: "netease", ID: "88"}
			url, err := n.GetDownloadURLWithQuality(song, string(model.AudioQualityLossless))
			if err != nil {
				t.Errorf("concurrent download failed: %v", err)
				return
			}
			results <- url
		}(i)
	}
	wg.Wait()
	close(results)
	for url := range results {
		if !strings.Contains(url, "a-lossless.flac") && !strings.Contains(url, "b-lossless.flac") {
			t.Fatalf("concurrent request returned unexpected url: %q", url)
		}
	}
}

// ---------------------------------------------------------------------------
// 详情响应缺失：单曲 not-found 与批量 incomplete
// ---------------------------------------------------------------------------

func TestParseSingleSongMissingMapsToNotFound(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(DetailAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: mustJSON(t, map[string]any{"code": 200, "songs": []any{}})}
	})

	song, err := n.Parse("https://music.163.com/song?id=29732995")
	if !errors.Is(err, errNeteaseSongNotFound) {
		t.Fatalf("Parse error = %v, want errNeteaseSongNotFound", err)
	}
	if song != nil {
		t.Fatalf("Parse returned unexpected song: %#v", song)
	}
}

func TestPlaylistDetailPartialResponseIsRejected(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(PlaylistAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: playlistDetailBody(t, 5)}
	})
	server.handle(DetailAPI, func(neteaseFakeCall) neteaseFakeResponse {
		// 只返回 3 首，少 2 首。
		return neteaseFakeResponse{body: songDetailBody(t, 1001, 3)}
	})

	songs, err := n.GetPlaylistSongs("7507256008")
	if err == nil {
		t.Fatalf("GetPlaylistSongs accepted a partial detail response with %d songs", len(songs))
	}
	if !errors.Is(err, errNeteaseDetailIncomplete) {
		t.Fatalf("error = %v, want errNeteaseDetailIncomplete", err)
	}
	if songs != nil {
		t.Fatalf("GetPlaylistSongs returned songs alongside incomplete error")
	}
}

// ---------------------------------------------------------------------------
// VIP 状态缓存归属
// ---------------------------------------------------------------------------

func TestVIPStatusCacheBelongsToCurrentAccount(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(UserAccountAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		if strings.Contains(call.cookie, "account-a") {
			return neteaseFakeResponse{body: mustJSON(t, map[string]any{
				"code":    200,
				"profile": map[string]any{"vipType": 11},
			})}
		}
		return neteaseFakeResponse{body: mustJSON(t, map[string]any{
			"code":    200,
			"profile": map[string]any{"vipType": 0},
		})}
	})

	isVip, err := n.IsVipAccount()
	if err != nil || !isVip {
		t.Fatalf("account A IsVipAccount = %v, %v; want true", isVip, err)
	}

	n.SetCookie(neteaseTestCookieB)
	isVip, err = n.IsVipAccount()
	if err != nil {
		t.Fatalf("account B IsVipAccount failed: %v", err)
	}
	if isVip {
		t.Fatal("account B reused account A VIP status from the instance cache")
	}
	if server.callCount(UserAccountAPI) < 2 {
		t.Fatalf("account B should query the account api, calls = %d", server.callCount(UserAccountAPI))
	}
}

// ---------------------------------------------------------------------------
// 搜索兜底失败 / 部分成功
// ---------------------------------------------------------------------------

func TestQualityProbeFallbackSearchErrorIsReported(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(SearchAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{err: errors.New("injected search outage")}
	})
	server.handle(DownloadEAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{err: errors.New("all levels rejected")}
	})

	options, err := n.AvailableQualityOptions()
	if err == nil {
		t.Fatalf("AvailableQualityOptions returned %v, nil; want the probe failure", options)
	}
	if options != nil {
		t.Fatalf("AvailableQualityOptions returned %d options alongside error", len(options))
	}

	// 失败结果不应被缓存：下一次调用必须重新请求。
	before := server.callCount(DownloadEAPI)
	if _, err := n.AvailableQualityOptions(); err == nil {
		t.Fatal("second AvailableQualityOptions should still fail")
	}
	if server.callCount(DownloadEAPI) <= before {
		t.Fatalf("probe failure was cached: DownloadEAPI calls stayed at %d", before)
	}
}

func TestQualityProbeFallbackSearchEmptyStillReportsError(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(SearchAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: searchBody(t)}
	})
	server.handle(DownloadEAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{err: errors.New("all levels rejected")}
	})

	options, err := n.AvailableQualityOptions()
	if err == nil {
		t.Fatalf("AvailableQualityOptions returned %v, nil; want the probe failure", options)
	}
	if len(options) != 0 {
		t.Fatalf("AvailableQualityOptions returned %v, want no options", qualityOptionValues(options))
	}
}

// TestQualityProbeFallbackDoesNotReprobeFixedSong 确认固定探测曲全档失败后，
// 搜索兜底只对搜索到的歌重走阶梯，不会把固定曲再试一遍。
func TestQualityProbeFallbackDoesNotReprobeFixedSong(t *testing.T) {
	server := newNeteaseFakeServer(t)
	n := newFakeNetease(t, neteaseTestCookieA, server)

	server.handle(SearchAPI, func(neteaseFakeCall) neteaseFakeResponse {
		return neteaseFakeResponse{body: searchBody(t, 3001)}
	})

	var mu sync.Mutex
	fixedProbeCalls := 0
	server.handle(DownloadEAPI, func(call neteaseFakeCall) neteaseFakeResponse {
		songID, level := eapiSongAndLevel(t, call.form)
		if songID == 496869422 {
			mu.Lock()
			fixedProbeCalls++
			mu.Unlock()
			return neteaseFakeResponse{err: errors.New("fixed probe rejected")}
		}
		if level == "standard" {
			return neteaseFakeResponse{body: downloadURLBody(t, "https://cdn.example/standard.mp3", level)}
		}
		return neteaseFakeResponse{err: errors.New("unavailable")}
	})

	options, err := n.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("AvailableQualityOptions failed: %v", err)
	}
	assertQualityValues(t, options, string(model.AudioQualityStandard))
	// 每个档位的每个 level 各试一次（spatial 有 sky/jyeffect 两个），只走一遍。
	want := 0
	for _, candidate := range neteaseQualityCandidates {
		want += len(candidate.levels)
	}
	if fixedProbeCalls != want {
		t.Fatalf("fixed probe song tried %d times, want %d (one pass, no repeat)", fixedProbeCalls, want)
	}
}
