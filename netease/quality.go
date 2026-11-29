package netease

import (
	"fmt"
	"strings"

	"github.com/guohuiyuan/music-lib/model"
)

const neteaseQualityProbeSongID = "496869422"
const neteaseQualityProbeKeyword = "周杰伦"

// neteaseQualityFallbackProbeCount 是固定探测曲失效时，从搜索关键词结果里
// 额外挑选的探测曲数量（不含固定探测曲本身）。
const neteaseQualityFallbackProbeCount = 4

type neteaseQualityCandidate struct {
	option model.AudioQualityOption
	levels []string
}

var neteaseQualityCandidates = []neteaseQualityCandidate{
	{option: model.AudioQualityOption{Value: model.AudioQualityMaster, Label: "超清母带", Format: "wav", VIP: true}, levels: []string{"jymaster"}},
	{option: model.AudioQualityOption{Value: model.AudioQualitySpatial, Label: "沉浸环绕声", Format: "flac", VIP: true}, levels: []string{"sky", "jyeffect"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityVivid, Label: "臻音全景声", Format: "mp3", VIP: true}, levels: []string{"vivid"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityAtmos, Label: "杜比全景声", Format: "flac", VIP: true}, levels: []string{"dolby"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityHiRes, Label: "Hi-Res 无损", Format: "flac", VIP: true}, levels: []string{"hires"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityLossless, Label: "无损音质", Format: "flac", VIP: true}, levels: []string{"lossless"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityHigh, Label: "高品质 320k", Format: "mp3", Bitrate: 320}, levels: []string{"exhigh"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityHigher, Label: "较高品质 192k", Format: "mp3", Bitrate: 192}, levels: []string{"higher"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityStandard, Label: "标准音质 128k", Format: "mp3", Bitrate: 128}, levels: []string{"standard"}},
}

// ListQualityOptions 返回网易云支持的全部音质档位。
func ListQualityOptions() []model.AudioQualityOption {
	options := make([]model.AudioQualityOption, 0, len(neteaseQualityCandidates))
	for _, candidate := range neteaseQualityCandidates {
		options = append(options, candidate.option)
	}
	return options
}

// AvailableQualityOptions 用当前账号探测网易云的播放接口。实际权益以返回的
// 音频流为准，而不是只看单独的 VIP 标记。
//
// 探测分两段：先只试固定的探测曲；固定曲拿不到任何档位（例如曲目下架或接口
// 临时拒绝）时，退到搜索关键词，再取几首歌继续探测。每段都按档位从高到低
// 逐档尝遍所有候选曲，任何一首歌成功就说明该档位可用，不会因为某首歌的接口
// 临时拒绝就把整条低档位阶梯误判成不可用。
//
// 结果按账号归属缓存，并在 Cookie 变化或缓存过期后失效。
func (n *Netease) AvailableQualityOptions() ([]model.AudioQualityOption, error) {
	account := n.accountSnapshot()

	n.mu.Lock()
	if n.availableQualityCache != nil &&
		n.availableQualityCacheAccount == account.key &&
		n.currentTime().Before(n.availableQualityCacheExpires) {
		options := append([]model.AudioQualityOption(nil), n.availableQualityCache...)
		n.mu.Unlock()
		return options, nil
	}
	n.mu.Unlock()

	options, probeErr := n.probeQualityOptionsWithAccount(account)

	// 只有探测成功（包括确实没有任何档位可用）才写缓存；探测报错时不落盘，
	// 下一次调用会重新走真实请求，而不是把一次临时故障缓存成“无可用档位”。
	if probeErr == nil || len(options) > 0 {
		n.rememberQualityOptions(account, options)
	}

	if len(options) > 0 {
		return append([]model.AudioQualityOption(nil), options...), nil
	}
	if probeErr != nil {
		return nil, probeErr
	}
	return []model.AudioQualityOption{}, nil
}

// probeQualityOptionsWithAccount 在不读缓存的情况下真实探测一次。返回 nil
// 表示探测期间确实没有任何档位可用，err 描述失败原因（若没有可用档位）。
func (n *Netease) probeQualityOptionsWithAccount(account neteaseAccount) ([]model.AudioQualityOption, error) {
	fixedProbeSong := &model.Song{
		Source: "netease",
		ID:     neteaseQualityProbeSongID,
	}

	options, firstErr := n.probeNeteaseQualityLadder(account, []*model.Song{fixedProbeSong})
	if len(options) > 0 {
		return options, nil
	}

	// 固定探测曲不可用时，退到搜索关键词。固定曲刚刚已逐档试过，不再重复
	// 请求；只需对搜索到的歌重走一遍档位阶梯。
	probeSongs := make([]*model.Song, 0, neteaseQualityFallbackProbeCount)
	seenSongIDs := map[string]struct{}{neteaseQualityProbeSongID: {}}
	if songs, err := n.searchQualityProbeSongs(account); err == nil {
		for i := range songs {
			if len(probeSongs) >= neteaseQualityFallbackProbeCount {
				break
			}
			if songs[i].ID == "" {
				continue
			}
			if _, exists := seenSongIDs[songs[i].ID]; exists {
				continue
			}
			if songs[i].Source == "" {
				songs[i].Source = "netease"
			}
			seenSongIDs[songs[i].ID] = struct{}{}
			probeSongs = append(probeSongs, &songs[i])
		}
	} else if firstErr == nil {
		firstErr = err
	}

	if len(probeSongs) > 0 {
		options, searchErr := n.probeNeteaseQualityLadder(account, probeSongs)
		if len(options) > 0 {
			return options, nil
		}
		if firstErr == nil {
			firstErr = searchErr
		}
	}
	return nil, firstErr
}

// searchQualityProbeSongs 用当前账号搜索兜底探测曲。
func (n *Netease) searchQualityProbeSongs(account neteaseAccount) ([]model.Song, error) {
	body, err := n.cloudSearchWithAccount(account, neteaseQualityProbeKeyword, 1, 10)
	if err != nil {
		return nil, err
	}
	songs, err := parseSearchSongs(body, account, n)
	if err != nil {
		return nil, err
	}
	return songs, nil
}

// probeNeteaseQualityLadder 按档位从高到低逐档探测，档位内逐个候选曲尝试。
// 返回第一个成功的档位及其全部更低档位。
func (n *Netease) probeNeteaseQualityLadder(
	account neteaseAccount,
	probeSongs []*model.Song,
) ([]model.AudioQualityOption, error) {
	var firstErr error
	for candidateIndex, candidate := range neteaseQualityCandidates {
		for _, song := range probeSongs {
			if song == nil {
				continue
			}
			_, err := n.getDownloadURLWithQualityWithAccount(account, song, string(candidate.option.Value))
			if err == nil {
				return neteaseQualityLadderFrom(candidateIndex), nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return nil, firstErr
}

// rememberQualityOptions 按账号归属写入实例级音质档位缓存。只有当前账号仍是
// 写入时的账号才落盘，避免并发切换 Cookie 后旧探测覆盖新账号的缓存。
func (n *Netease) rememberQualityOptions(account neteaseAccount, options []model.AudioQualityOption) {
	// 只把结果写回它所属账号的槽位：即使调用期间 Cookie 已切换到别的账号，
	// 也仍然按发起探测时的账号哈希归档，缓存键与请求身份保持一致。
	n.mu.Lock()
	defer n.mu.Unlock()
	if options == nil {
		options = []model.AudioQualityOption{}
	}
	n.availableQualityCache = append([]model.AudioQualityOption(nil), options...)
	n.availableQualityCacheAccount = account.key
	n.availableQualityCacheExpires = n.currentTime().Add(availableQualityCacheTTL)
}

// neteaseQualityLadderFrom 返回探测成功的档位及其全部更低档位。账号权益是一个
// 能力区间：能拿到 320 kbps 就说明 192 kbps 和 128 kbps 也可用，即使某首歌的
// 低档位接口暂时拒绝探测。
func neteaseQualityLadderFrom(highestAvailableIndex int) []model.AudioQualityOption {
	if highestAvailableIndex < 0 || highestAvailableIndex >= len(neteaseQualityCandidates) {
		return nil
	}
	options := make([]model.AudioQualityOption, 0, len(neteaseQualityCandidates)-highestAvailableIndex)
	for _, candidate := range neteaseQualityCandidates[highestAvailableIndex:] {
		options = append(options, candidate.option)
	}
	return options
}

func neteaseCandidateForQuality(quality model.AudioQuality) (neteaseQualityCandidate, bool) {
	switch quality {
	case model.AudioQualityMaster:
		return neteaseQualityCandidates[0], true
	case model.AudioQualitySpatial:
		return neteaseQualityCandidates[1], true
	case model.AudioQualityVivid:
		return neteaseQualityCandidates[2], true
	case model.AudioQualityAtmos:
		return neteaseQualityCandidates[3], true
	case model.AudioQualityStandard:
		return neteaseQualityCandidates[8], true
	case model.AudioQualityHigher:
		return neteaseQualityCandidates[7], true
	case model.AudioQualityHigh:
		return neteaseQualityCandidates[6], true
	case model.AudioQualityLossless:
		return neteaseQualityCandidates[5], true
	case model.AudioQualityHiRes:
		return neteaseQualityCandidates[4], true
	default:
		return neteaseQualityCandidate{}, false
	}
}

func neteaseLevelsForQuality(quality string) ([]string, bool) {
	normalized, ok := model.NormalizeAudioQuality(quality)
	if !ok {
		return nil, false
	}
	candidate, ok := neteaseCandidateForQuality(normalized)
	if !ok {
		return nil, false
	}
	return append([]string(nil), candidate.levels...), true
}

func neteaseLevelForQuality(quality string) (string, bool) {
	levels, ok := neteaseLevelsForQuality(quality)
	if !ok || len(levels) == 0 {
		return "", false
	}
	return levels[0], true
}

func neteaseQualityForLevel(level string) (model.AudioQuality, bool) {
	level = strings.ToLower(strings.TrimSpace(level))
	for _, candidate := range neteaseQualityCandidates {
		for _, candidateLevel := range candidate.levels {
			if level == candidateLevel {
				return candidate.option.Value, true
			}
		}
	}
	return "", false
}

func neteaseAudioQuality(bitrate int, ext string, level string) model.AudioQuality {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "jymaster":
		return model.AudioQualityMaster
	case "sky", "jyeffect":
		return model.AudioQualitySpatial
	case "vivid":
		return model.AudioQualityVivid
	case "dolby":
		return model.AudioQualityAtmos
	case "hires":
		return model.AudioQualityHiRes
	case "lossless":
		return model.AudioQualityLossless
	case "exhigh":
		return model.AudioQualityHigh
	case "higher":
		return model.AudioQualityHigher
	case "standard":
		return model.AudioQualityStandard
	}

	ext = strings.ToLower(strings.TrimSpace(ext))
	switch {
	case ext == "wav" && bitrate >= 2_000_000:
		return model.AudioQualityMaster
	case (ext == "flac" || ext == "wav") && bitrate >= 1_000_000:
		return model.AudioQualityHiRes
	case ext == "flac" || ext == "wav" || bitrate >= 700_000:
		return model.AudioQualityLossless
	case bitrate >= 280_000:
		return model.AudioQualityHigh
	case bitrate >= 160_000:
		return model.AudioQualityHigher
	case bitrate >= 96_000:
		return model.AudioQualityStandard
	default:
		return model.AudioQualityLow
	}
}

func neteaseQualityAtLeast(actual model.AudioQuality, requested model.AudioQuality) bool {
	rank := func(quality model.AudioQuality) int {
		switch quality {
		case model.AudioQualityMaster:
			return 9
		case model.AudioQualitySpatial:
			return 8
		case model.AudioQualityVivid:
			return 7
		case model.AudioQualityAtmos:
			return 6
		case model.AudioQualityHiRes:
			return 5
		case model.AudioQualityLossless:
			return 4
		case model.AudioQualityHigh:
			return 3
		case model.AudioQualityHigher:
			return 2
		case model.AudioQualityStandard:
			return 1
		default:
			return 0
		}
	}
	return rank(actual) >= rank(requested) && rank(requested) > 0
}

func neteaseQualityError(quality string) error {
	return fmt.Errorf("netease audio quality %s is unavailable for this song or account", quality)
}
