package netease

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/utils"
)

const (
	Referer                = "https://music.163.com/"
	SearchAPI              = "https://interface3.music.163.com/eapi/cloudsearch/pc"
	DownloadAPI            = "http://music.163.com/weapi/song/enhance/player/url"
	DownloadEAPI           = "https://interface3.music.163.com/eapi/song/enhance/player/url/v1"
	DetailAPI              = "https://music.163.com/weapi/v3/song/detail"
	PlaylistAPI            = "https://music.163.com/weapi/v3/playlist/detail"
	PlaylistCategoryAPI    = "https://music.163.com/weapi/playlist/catalogue"
	CategoryPlaylistAPI    = "https://music.163.com/weapi/playlist/list"
	UserPlaylistAPI        = "https://music.163.com/weapi/user/playlist"
	AlbumAPI               = "https://music.163.com/weapi/v1/album/%s"
	UserAccountAPI         = "https://music.163.com/weapi/nuser/account/get"
	RecommendedPlaylistAPI = "https://music.163.com/weapi/personalized/playlist"
)

type Netease struct {
	// mu 保护 cookie 和按账号归属的实例缓存。每次对外调用开始时取一份账号
	// 快照，后续的请求头与缓存键都来自同一份快照：并发切换 Cookie 时，一个
	// 请求不会把自己账号的结果写进另一个账号的缓存槽。
	mu                           sync.Mutex
	cookie                       string
	isVipCache                   *bool
	isVipCacheAccount            string
	isVipCacheExpires            time.Time
	availableQualityCache        []model.AudioQualityOption
	availableQualityCacheAccount string
	availableQualityCacheExpires time.Time

	// post/now 是可注入的测试接缝，生产环境为 nil，分别回落到 utils.Post 和
	// time.Now。
	post neteasePostFunc
	now  func() time.Time
}

// neteasePostFunc 与 utils.Post 的签名一致，便于在本地样例中替换真实网络。
type neteasePostFunc func(url string, body io.Reader, opts ...utils.RequestOption) ([]byte, error)

// neteaseAccount 是一次调用使用的账号快照。cookie 用于请求头，key 是它的
// 稳定哈希，用作所有按账号隔离的缓存键。
type neteaseAccount struct {
	cookie string
	key    string
}

func newNeteaseAccount(cookie string) neteaseAccount {
	return neteaseAccount{cookie: cookie, key: utils.MD5(cookie)}
}

// accountSnapshot 在调用开始处冻结当前 Cookie，供本次调用全程使用。
func (n *Netease) accountSnapshot() neteaseAccount {
	n.mu.Lock()
	cookie := n.cookie
	n.mu.Unlock()
	return newNeteaseAccount(cookie)
}

// SetCookie 更新实例的登录 Cookie。切换账号时丢弃实例上按旧账号建立的 VIP
// 状态、音质档位缓存，避免把旧账号的探测结果当成新账号的能力。
func (n *Netease) SetCookie(cookie string) {
	normalized := withClientIdentity(cookie)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cookie == normalized {
		return
	}
	n.cookie = normalized
	n.isVipCache = nil
	n.isVipCacheAccount = ""
	n.isVipCacheExpires = time.Time{}
	n.availableQualityCache = nil
	n.availableQualityCacheAccount = ""
	n.availableQualityCacheExpires = time.Time{}
}

// Cookie 返回当前请求使用的 Cookie（已补齐客户端标识）。
func (n *Netease) Cookie() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cookie
}

func (n *Netease) currentTime() time.Time {
	if n.now != nil {
		return n.now()
	}
	return time.Now()
}

func (n *Netease) httpPost(url string, body io.Reader, opts ...utils.RequestOption) ([]byte, error) {
	if n.post != nil {
		return n.post(url, body, opts...)
	}
	return utils.Post(url, body, opts...)
}

type neteaseLinkKind string

const (
	neteaseLinkUnknown  neteaseLinkKind = ""
	neteaseLinkSong     neteaseLinkKind = "song"
	neteaseLinkAlbum    neteaseLinkKind = "album"
	neteaseLinkPlaylist neteaseLinkKind = "playlist"
)

var (
	errInvalidNeteaseLink      = errors.New("invalid netease link")
	errNeteasePlaylistLink     = errors.New("netease playlist link detected, use ParsePlaylist")
	errNeteaseAlbumLink        = errors.New("netease album link detected, use ParseAlbum")
	errNeteaseInvalidAlbumLink = errors.New("invalid netease album link")
	errNeteaseInvalidListLink  = errors.New("invalid netease playlist link")
	errNeteaseSongNotFound     = errors.New("netease song not found")
	// errNeteaseDetailIncomplete 表示歌曲详情接口没有返回请求中的全部歌曲。
	errNeteaseDetailIncomplete = errors.New("netease song detail response incomplete")
)

type cachedDownloadURL struct {
	url       string
	ext       string
	expiresAt time.Time
}

type cachedVIPStatus struct {
	isVip     bool
	expiresAt time.Time
}

// downloadURLCache 是进程级共享的下载地址缓存。键里包含 Cookie 哈希，因此不同
// 账号之间天然隔离；同一账号在 Cookie 变化后也不会命中原先的地址。
var downloadURLCache = struct {
	sync.Mutex
	items map[string]cachedDownloadURL
}{items: make(map[string]cachedDownloadURL)}

var vipStatusCache = struct {
	sync.Mutex
	items map[string]cachedVIPStatus
}{items: make(map[string]cachedVIPStatus)}

const downloadURLCacheTTL = 10 * time.Minute
const vipStatusCacheTTL = 10 * time.Minute

// availableQualityCacheTTL 限制实例上探测结果的复用时长，过期后重新走真实
// 播放接口确认当前账号权益。
const availableQualityCacheTTL = 10 * time.Minute

// New 创建网易云客户端。Cookie 会保留调用方的登录字段，并在缺失时补上高档
// 音质需要的 PC 客户端标识；调用方传入的 os/appver 不会被覆盖。
func New(cookie string) *Netease { return &Netease{cookie: withClientIdentity(cookie)} }

var defaultNetease = New("")

func (n *Netease) getCachedVIPStatus(account neteaseAccount) (bool, bool) {
	now := n.currentTime()

	vipStatusCache.Lock()
	defer vipStatusCache.Unlock()

	item, ok := vipStatusCache.items[account.key]
	if !ok {
		return false, false
	}
	if !now.Before(item.expiresAt) {
		delete(vipStatusCache.items, account.key)
		return false, false
	}
	return item.isVip, true
}

func (n *Netease) setCachedVIPStatus(account neteaseAccount, isVip bool) {
	vipStatusCache.Lock()
	defer vipStatusCache.Unlock()
	vipStatusCache.items[account.key] = cachedVIPStatus{
		isVip:     isVip,
		expiresAt: n.currentTime().Add(vipStatusCacheTTL),
	}
}

// cloudSearch 调用共享的网易云搜索接口。
func (n *Netease) cloudSearch(keyword string, searchType int, limit int) ([]byte, error) {
	return n.cloudSearchWithAccount(n.accountSnapshot(), keyword, searchType, limit)
}

func (n *Netease) cloudSearchWithAccount(account neteaseAccount, keyword string, searchType int, limit int) ([]byte, error) {
	payload := map[string]interface{}{
		"s":      keyword,
		"type":   searchType,
		"offset": 0,
		"limit":  limit,
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("params", EncryptEApi(SearchAPI, string(payloadJSON)))

	headers := []utils.RequestOption{
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Content-Type", "application/x-www-form-urlencoded"),
		utils.WithHeader("Cookie", account.cookie),
		utils.WithRandomIPHeader(),
	}

	return n.httpPost(SearchAPI, strings.NewReader(form.Encode()), headers...)
}

// joinArtistNames 拼接用于展示的歌手名。
func joinArtistNames(names []string) string {
	return strings.Join(names, ", ")
}

// fetchAlbumDetail 返回专辑信息和歌曲。
func (n *Netease) fetchAlbumDetail(albumID string) (*model.Playlist, []model.Song, error) {
	account := n.accountSnapshot()
	reqData := map[string]interface{}{
		"csrf_token": "",
	}
	reqJSON, _ := json.Marshal(reqData)
	params, encSecKey := EncryptWeApi(string(reqJSON))
	form := url.Values{}
	form.Set("params", params)
	form.Set("encSecKey", encSecKey)

	headers := []utils.RequestOption{
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Content-Type", "application/x-www-form-urlencoded"),
		utils.WithHeader("Cookie", account.cookie),
		utils.WithRandomIPHeader(),
	}

	body, err := n.httpPost(fmt.Sprintf(AlbumAPI, albumID), strings.NewReader(form.Encode()), headers...)
	if err != nil {
		return nil, nil, err
	}

	var resp struct {
		Code  int `json:"code"`
		Album struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			PicURL      string `json:"picUrl"`
			Size        int    `json:"size"`
			Company     string `json:"company"`
			Description string `json:"description"`
			BriefDesc   string `json:"briefDesc"`
			PublishTime int64  `json:"publishTime"`
			Artist      struct {
				Name string `json:"name"`
			} `json:"artist"`
			Artists []struct {
				Name string `json:"name"`
			} `json:"artists"`
		} `json:"album"`
		Songs []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
			Ar   []struct {
				Name string `json:"name"`
			} `json:"ar"`
			Al struct {
				ID     int64  `json:"id"`
				Name   string `json:"name"`
				PicURL string `json:"picUrl"`
			} `json:"al"`
			Dt        int `json:"dt"`
			Privilege struct {
				Fl int `json:"fl"`
			} `json:"privilege"`
			H struct {
				Size int64 `json:"size"`
			} `json:"h"`
			M struct {
				Size int64 `json:"size"`
			} `json:"m"`
			L struct {
				Size int64 `json:"size"`
			} `json:"l"`
		} `json:"songs"`
	}

	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, fmt.Errorf("netease album detail json parse error: %w", err)
	}
	if resp.Code != 200 {
		return nil, nil, fmt.Errorf("netease api error code: %d", resp.Code)
	}

	artistName := resp.Album.Artist.Name
	if artistName == "" && len(resp.Album.Artists) > 0 {
		names := make([]string, 0, len(resp.Album.Artists))
		for _, artist := range resp.Album.Artists {
			if artist.Name != "" {
				names = append(names, artist.Name)
			}
		}
		artistName = joinArtistNames(names)
	}

	description := resp.Album.Description
	if description == "" {
		description = resp.Album.BriefDesc
	}

	album := &model.Playlist{
		Source:      "netease",
		ID:          strconv.FormatInt(resp.Album.ID, 10),
		Name:        resp.Album.Name,
		Cover:       resp.Album.PicURL,
		TrackCount:  resp.Album.Size,
		Creator:     artistName,
		Description: description,
		Link:        fmt.Sprintf("https://music.163.com/#/album?id=%d", resp.Album.ID),
		Extra: map[string]string{
			"type":         "album",
			"company":      resp.Album.Company,
			"publish_time": strconv.FormatInt(resp.Album.PublishTime, 10),
		},
	}

	songs := make([]model.Song, 0, len(resp.Songs))
	for _, item := range resp.Songs {
		artistNames := make([]string, 0, len(item.Ar))
		for _, artist := range item.Ar {
			if artist.Name != "" {
				artistNames = append(artistNames, artist.Name)
			}
		}

		var size int64
		if item.Privilege.Fl >= 320000 && item.H.Size > 0 {
			size = item.H.Size
		} else if item.Privilege.Fl >= 192000 && item.M.Size > 0 {
			size = item.M.Size
		} else {
			size = item.L.Size
		}

		duration := item.Dt / 1000
		bitrate := 128
		if duration > 0 && size > 0 {
			bitrate = int(size * 8 / 1000 / int64(duration))
		}

		songs = append(songs, model.Song{
			Source:   "netease",
			ID:       strconv.FormatInt(item.ID, 10),
			Name:     item.Name,
			Artist:   joinArtistNames(artistNames),
			Album:    item.Al.Name,
			AlbumID:  strconv.FormatInt(item.Al.ID, 10),
			Duration: duration,
			Size:     size,
			Bitrate:  bitrate,
			Cover:    item.Al.PicURL,
			Link:     fmt.Sprintf("https://music.163.com/#/song?id=%d", item.ID),
			Extra: map[string]string{
				"song_id":  strconv.FormatInt(item.ID, 10),
				"album_id": strconv.FormatInt(item.Al.ID, 10),
			},
		})
	}

	return album, songs, nil
}

func (n *Netease) fetchPlaylistDetail(playlistID string) (*model.Playlist, []model.Song, error) {
	return n.fetchPlaylistDetailLimited(playlistID, 0)
}

// fetchPlaylistDetailLimited 获取歌单信息和歌曲。
// maxSongs 限制抓取的歌曲数量（0 表示不限制）。
func (n *Netease) fetchPlaylistDetailLimited(playlistID string, maxSongs int) (*model.Playlist, []model.Song, error) {
	account := n.accountSnapshot()
	reqData := map[string]interface{}{
		"id":         playlistID,
		"n":          0, // 0表示不直接返回详情，我们只需要ID列表
		"csrf_token": "",
	}
	reqJSON, _ := json.Marshal(reqData)
	params, encSecKey := EncryptWeApi(string(reqJSON))
	form := url.Values{}
	form.Set("params", params)
	form.Set("encSecKey", encSecKey)

	headers := []utils.RequestOption{
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Content-Type", "application/x-www-form-urlencoded"),
		utils.WithHeader("Cookie", account.cookie),
		utils.WithRandomIPHeader(),
	}

	body, err := n.httpPost(PlaylistAPI, strings.NewReader(form.Encode()), headers...)
	if err != nil {
		return nil, nil, err
	}

	var resp struct {
		Code     int `json:"code"`
		Playlist struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			CoverImgURL string `json:"coverImgUrl"`
			Description string `json:"description"`
			PlayCount   int    `json:"playCount"`
			TrackCount  int    `json:"trackCount"`
			Creator     struct {
				Nickname string `json:"nickname"`
			} `json:"creator"`
			// 使用 trackIds，方便后续单独拉取完整列表。
			TrackIds []struct {
				ID int64 `json:"id"`
			} `json:"trackIds"`
		} `json:"playlist"`
	}

	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, fmt.Errorf("netease playlist detail json parse error: %w", err)
	}
	if resp.Code != 200 {
		return nil, nil, fmt.Errorf("netease api error code: %d", resp.Code)
	}

	// 构建歌单信息。
	playlist := &model.Playlist{
		Source:      "netease",
		ID:          strconv.FormatInt(resp.Playlist.ID, 10),
		Name:        resp.Playlist.Name,
		Cover:       resp.Playlist.CoverImgURL,
		TrackCount:  resp.Playlist.TrackCount,
		PlayCount:   resp.Playlist.PlayCount,
		Creator:     resp.Playlist.Creator.Nickname,
		Description: resp.Playlist.Description,
		Link:        fmt.Sprintf("https://music.163.com/#/playlist?id=%d", resp.Playlist.ID),
	}

	// 先收集所有歌曲 ID。
	var allIDs []string
	for _, tid := range resp.Playlist.TrackIds {
		allIDs = append(allIDs, strconv.FormatInt(tid.ID, 10))
	}
	if maxSongs > 0 && len(allIDs) > maxSongs {
		allIDs = allIDs[:maxSongs]
	}

	// 分批获取歌曲详情。任何一批在有限次重试后仍然失败，都必须让调用方
	// 看到错误，而不是把缺了若干首的半截歌单当成完整结果返回。
	allSongs := make([]model.Song, 0, len(allIDs))
	batchSize := 500
	for i := 0; i < len(allIDs); i += batchSize {
		end := i + batchSize
		if end > len(allIDs) {
			end = len(allIDs)
		}

		batchIDs := allIDs[i:end]
		batchSongs, err := n.fetchSongsBatchWithAccount(account, batchIDs)
		if err != nil {
			return playlist, nil, fmt.Errorf(
				"netease playlist %s song detail batch [%d:%d] failed after %d attempts: %w",
				playlistID, i, end, neteaseSongDetailMaxAttempts, err,
			)
		}
		allSongs = append(allSongs, batchSongs...)
	}

	return playlist, allSongs, nil
}

// neteaseSongDetailMaxAttempts 是单批歌曲详情的最大尝试次数（含首次）。
const neteaseSongDetailMaxAttempts = 3

// fetchSongsBatch 分批获取歌曲详情。
func (n *Netease) fetchSongsBatch(songIDs []string) ([]model.Song, error) {
	return n.fetchSongsBatchWithAccount(n.accountSnapshot(), songIDs)
}

func (n *Netease) fetchSongsBatchWithAccount(account neteaseAccount, songIDs []string) ([]model.Song, error) {
	var lastErr error
	for attempt := 0; attempt < neteaseSongDetailMaxAttempts; attempt++ {
		songs, err := n.fetchSongsBatchOnce(account, songIDs)
		if err == nil {
			return songs, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (n *Netease) fetchSongsBatchOnce(account neteaseAccount, songIDs []string) ([]model.Song, error) {
	if len(songIDs) == 0 {
		return nil, nil
	}

	// 构造 c 参数：[{"id":123},{"id":456},...]
	var cList []map[string]interface{}
	for _, id := range songIDs {
		cList = append(cList, map[string]interface{}{"id": id})
	}
	cJSON, _ := json.Marshal(cList)
	idsJSON, _ := json.Marshal(songIDs)

	reqData := map[string]interface{}{
		"c":   string(cJSON),
		"ids": string(idsJSON),
	}
	reqJSON, _ := json.Marshal(reqData)
	params, encSecKey := EncryptWeApi(string(reqJSON))

	form := url.Values{}
	form.Set("params", params)
	form.Set("encSecKey", encSecKey)

	headers := []utils.RequestOption{
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Content-Type", "application/x-www-form-urlencoded"),
		utils.WithHeader("Cookie", account.cookie),
		utils.WithRandomIPHeader(),
	}

	body, err := n.httpPost(DetailAPI, strings.NewReader(form.Encode()), headers...)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Code  int `json:"code"`
		Songs []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
			Ar   []struct {
				Name string `json:"name"`
			} `json:"ar"`
			Al struct {
				Name   string `json:"name"`
				PicURL string `json:"picUrl"`
			} `json:"al"`
			Dt int `json:"dt"`
		} `json:"songs"`
	}

	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	if resp.Code != 200 {
		return nil, fmt.Errorf("netease song detail api error code: %d", resp.Code)
	}
	// 详情接口对不存在的 ID 会返回空列表。若整批都没有结果而请求的 ID 不为空，
	// 这说明这一批没有拿到可信数据，按失败处理，避免静默丢歌。
	if len(resp.Songs) == 0 {
		return nil, errNeteaseDetailIncomplete
	}
	// 响应里缺了请求 ID 中的任何一首，都意味着这一批数据不完整；同样按失败
	// 处理，宁可让调用方收到明确错误，也不返回短一截的歌单。
	requested := make(map[string]struct{}, len(songIDs))
	for _, id := range songIDs {
		requested[id] = struct{}{}
	}
	for _, item := range resp.Songs {
		delete(requested, strconv.FormatInt(item.ID, 10))
	}
	if len(requested) > 0 {
		return nil, fmt.Errorf(
			"%w: %d of %d requested songs missing",
			errNeteaseDetailIncomplete, len(requested), len(songIDs),
		)
	}

	var songs []model.Song
	for _, item := range resp.Songs {
		var artistNames []string
		for _, ar := range item.Ar {
			artistNames = append(artistNames, ar.Name)
		}

		songs = append(songs, model.Song{
			Source:   "netease",
			ID:       strconv.FormatInt(item.ID, 10),
			Name:     item.Name,
			Artist:   strings.Join(artistNames, "、"),
			Album:    item.Al.Name,
			Duration: item.Dt / 1000,
			Cover:    item.Al.PicURL,
			Link:     fmt.Sprintf("https://music.163.com/#/song?id=%d", item.ID),
			Extra: map[string]string{
				"song_id": strconv.FormatInt(item.ID, 10),
			},
		})
	}
	return songs, nil
}

func parseNeteaseLink(link string) (neteaseLinkKind, string, error) {
	candidates := []string{link}

	if parsed, err := url.Parse(link); err == nil {
		if parsed.Path != "" && parsed.Path != "/" {
			pathCandidate := parsed.Path
			if parsed.RawQuery != "" {
				pathCandidate += "?" + parsed.RawQuery
			}
			candidates = append(candidates, pathCandidate)
		}
		if fragment := strings.TrimSpace(strings.TrimPrefix(parsed.Fragment, "!")); fragment != "" {
			candidates = append(candidates, fragment)
		}
	}

	for _, candidate := range candidates {
		if kind, id, ok := parseNeteaseLinkCandidate(candidate); ok {
			return kind, id, nil
		}
	}

	return neteaseLinkUnknown, "", errInvalidNeteaseLink
}

func parseNeteaseLinkCandidate(candidate string) (neteaseLinkKind, string, bool) {
	parsed, err := url.Parse(candidate)
	if err != nil {
		return neteaseLinkUnknown, "", false
	}

	var kind neteaseLinkKind
	segments := strings.FieldsFunc(strings.ToLower(parsed.Path), func(r rune) bool {
		return r == '/'
	})
	for _, segment := range segments {
		switch segment {
		case string(neteaseLinkSong):
			kind = neteaseLinkSong
		case string(neteaseLinkAlbum):
			kind = neteaseLinkAlbum
		case string(neteaseLinkPlaylist):
			kind = neteaseLinkPlaylist
		}
	}

	id := parsed.Query().Get("id")
	if !isDigits(id) {
		id = ""
	}

	if kind == neteaseLinkUnknown && len(segments) >= 2 {
		last := segments[len(segments)-1]
		prev := segments[len(segments)-2]
		if isDigits(last) {
			switch prev {
			case string(neteaseLinkSong):
				kind = neteaseLinkSong
			case string(neteaseLinkAlbum):
				kind = neteaseLinkAlbum
			case string(neteaseLinkPlaylist):
				kind = neteaseLinkPlaylist
			}
			if kind != neteaseLinkUnknown {
				id = last
			}
		}
	}

	if kind == neteaseLinkUnknown || id == "" {
		return neteaseLinkUnknown, "", false
	}

	return kind, id, true
}

func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

// downloadURLCacheKey 把账号哈希嵌进缓存键：不同 Cookie 的下载地址互不复用。
func downloadURLCacheKey(account neteaseAccount, songID string, levels string) string {
	return songID + ":" + levels + ":" + account.key
}

func (n *Netease) getCachedDownloadURL(account neteaseAccount, songID string, levels string) (cachedDownloadURL, bool) {
	key := downloadURLCacheKey(account, songID, levels)
	now := n.currentTime()

	downloadURLCache.Lock()
	defer downloadURLCache.Unlock()

	item, ok := downloadURLCache.items[key]
	if !ok {
		return cachedDownloadURL{}, false
	}
	if !now.Before(item.expiresAt) {
		delete(downloadURLCache.items, key)
		return cachedDownloadURL{}, false
	}
	return item, true
}

func (n *Netease) setCachedDownloadURL(account neteaseAccount, songID string, levels string, url string, ext string) {
	if strings.TrimSpace(url) == "" {
		return
	}
	key := downloadURLCacheKey(account, songID, levels)

	downloadURLCache.Lock()
	defer downloadURLCache.Unlock()
	downloadURLCache.items[key] = cachedDownloadURL{
		url:       url,
		ext:       ext,
		expiresAt: n.currentTime().Add(downloadURLCacheTTL),
	}
}

func preferredDownloadLevels(s *model.Song) []string {
	if s != nil && s.Extra != nil {
		level := strings.ToLower(strings.TrimSpace(s.Extra["netease_level"]))
		if level == "" {
			level = strings.ToLower(strings.TrimSpace(s.Extra["level"]))
		}
		switch level {
		case "standard", "higher", "exhigh", "lossless", "hires",
			"dolby", "vivid", "sky", "jyeffect", "jymaster":
			return []string{level}
		}
	}
	return []string{
		"jymaster",
		"sky",
		"jyeffect",
		"vivid",
		"dolby",
		"hires",
		"lossless",
		"exhigh",
		"higher",
		"standard",
	}
}

// getEAPIDownloadURL 获取下载地址，以及描述实际返回音频流的元数据。
func (n *Netease) getEAPIDownloadURL(account neteaseAccount, songID string, quality string) (string, string, int, string, error) {
	idNum, err := strconv.Atoi(songID)
	if err != nil {
		return "", "", 0, "", fmt.Errorf("invalid song id: %v", err)
	}

	headerJSON := `{"os":"pc","appver":"","osver":"","deviceId":"pyncm!","requestId":"12345678"}`
	encodeType := "flac"
	if strings.EqualFold(strings.TrimSpace(quality), "vivid") {
		// 网易云目前只通过 Android 客户端开放 vivid 音质。
		headerJSON = `{"os":"android","appver":"9.5.61","osver":"","deviceId":"pyncm!","requestId":"12345678"}`
		encodeType = "mp3"
	}

	payload := map[string]interface{}{
		"ids":        []int{idNum},
		"level":      quality,
		"encodeType": encodeType,
		"header":     headerJSON,
	}

	payloadBytes, _ := json.Marshal(payload)
	params := EncryptEApi(DownloadEAPI, string(payloadBytes))

	form := url.Values{}
	form.Set("params", params)

	headers := []utils.RequestOption{
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Content-Type", "application/x-www-form-urlencoded"),
		utils.WithHeader("Cookie", account.cookie),
		utils.WithRandomIPHeader(),
	}

	body, err := n.httpPost(DownloadEAPI, strings.NewReader(form.Encode()), headers...)
	if err != nil {
		return "", "", 0, "", err
	}

	var resp struct {
		Data []struct {
			URL        string `json:"url"`
			Code       int    `json:"code"`
			Type       string `json:"type"`
			Bitrate    int    `json:"br"`
			Level      string `json:"level"`
			EncodeType string `json:"encodeType"`
		} `json:"data"`
	}

	if err := json.Unmarshal(body, &resp); err != nil {
		return "", "", 0, "", fmt.Errorf("eapi json parse error: %w", err)
	}
	if len(resp.Data) == 0 || resp.Data[0].URL == "" {
		return "", "", 0, "", errors.New("eapi download url not found")
	}
	item := resp.Data[0]
	actualLevel := strings.ToLower(strings.TrimSpace(item.Level))
	ext := normalizeNeteaseAudioType(
		firstNeteaseNonEmpty(item.Type, item.EncodeType),
		actualLevel,
	)
	return item.URL, ext, item.Bitrate, actualLevel, nil
}

func normalizeNeteaseAudioType(audioType string, actualLevel string) string {
	audioType = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(audioType, ".")))
	switch audioType {
	case "flac", "mp3", "m4a", "wav":
		return audioType
	}
	switch strings.ToLower(strings.TrimSpace(actualLevel)) {
	case "lossless", "hires":
		return "flac"
	default:
		return ""
	}
}

func firstNeteaseNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
