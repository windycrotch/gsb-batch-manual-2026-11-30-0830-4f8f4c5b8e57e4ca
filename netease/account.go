package netease

import (
	"encoding/json"
	"fmt"
	"github.com/guohuiyuan/music-lib/utils"
	"net/url"
	"strings"
)

// IsVipAccount 报告当前账号是否为 VIP。
func (n *Netease) IsVipAccount() (bool, error) {
	return n.isVipAccountWithAccount(n.accountSnapshot())
}

func (n *Netease) isVipAccountWithAccount(account neteaseAccount) (bool, error) {
	n.mu.Lock()
	if n.isVipCache != nil && n.isVipCacheAccount == account.key && n.currentTime().Before(n.isVipCacheExpires) {
		isVip := *n.isVipCache
		n.mu.Unlock()
		return isVip, nil
	}
	n.mu.Unlock()

	if account.cookie == "" {
		n.rememberVIPStatus(account, false)
		return false, nil
	}

	if cached, ok := n.getCachedVIPStatus(account); ok {
		n.rememberVIPStatus(account, cached)
		return cached, nil
	}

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

	body, err := n.httpPost(UserAccountAPI, strings.NewReader(form.Encode()), headers...)
	if err != nil {
		return false, fmt.Errorf("failed to fetch user account info: %w", err)
	}

	var resp struct {
		Code    int `json:"code"`
		Profile struct {
			VipType int `json:"vipType"`
		} `json:"profile"`
	}

	if err := json.Unmarshal(body, &resp); err != nil {
		return false, fmt.Errorf("netease user account json parse error: %w", err)
	}

	isVip := resp.Code == 200 && resp.Profile.VipType != 0
	n.rememberVIPStatus(account, isVip)
	n.setCachedVIPStatus(account, isVip)
	return isVip, nil
}

// rememberVIPStatus 把结果按发起请求时的账号哈希归档。读取时只在该哈希与
// 当前账号一致时命中，因此并发切 Cookie 后旧账号的结果不会被新账号复用。
func (n *Netease) rememberVIPStatus(account neteaseAccount, isVip bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	value := isVip
	n.isVipCache = &value
	n.isVipCacheAccount = account.key
	n.isVipCacheExpires = n.currentTime().Add(vipStatusCacheTTL)
}
