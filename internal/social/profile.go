package social

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

type profile struct {
	Name    string `json:"name,omitempty"`
	Picture string `json:"picture,omitempty"`
}

type loginIdentity struct {
	Subject string `json:"sub"`
	profile
}

// GoTrue accepts OIDC profile claims and the older Supabase aliases. Missing
// values must stay absent so a failed lookup doesn't blank existing metadata.
func (i loginIdentity) claims() map[string]string {
	claims := map[string]string{"sub": i.Subject, "id": i.Subject}
	if i.Name != "" {
		claims["name"], claims["nickname"], claims["full_name"] = i.Name, i.Name, i.Name
	}
	if i.Picture != "" {
		claims["picture"], claims["avatar_url"] = i.Picture, i.Picture
	}
	return claims
}

func (g *Gateway) exchange(ctx context.Context, c Config, code string) loginIdentity {
	token := g.exchangeToken(ctx, c, code)
	if token.access == "" || token.id == "" || len(token.id) > 256 || strings.ContainsAny(token.id, " \t\r\n") {
		return loginIdentity{}
	}
	// The validated token alone determines the account. Profile lookup is
	// optional, bounded separately, and never repeated on token redemption.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	p, reason := g.fetchProfile(ctx, c, token)
	p.Name = strings.TrimSpace(p.Name)
	if len(p.Name) > 256 || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 {
		p.Name = ""
	}
	p.Picture = avatarURL(p.Picture)
	if p.Name == "" || p.Picture == "" {
		if reason == "" {
			reason = "missing_fields"
		}
		// Never log the request, response, or transport error. Some platforms
		// require the access token in the query string.
		slog.Warn("social profile incomplete", "provider", c.Provider, "result", reason)
	}
	return loginIdentity{Subject: c.AppID + ":" + token.id, profile: p}
}

func avatarURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) > 2048 || strings.ContainsAny(raw, " \\") {
		return ""
	}
	// Some platforms still return protocol-relative or HTTP CDN links.
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	} else if strings.HasPrefix(raw, "http://") {
		raw = "https://" + raw[len("http://"):]
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return raw
}

func (g *Gateway) fetchProfile(ctx context.Context, c Config, token platformToken) (profile, string) {
	switch c.Provider {
	case "douyin":
		return g.douyinProfile(ctx, c, token)
	case "tiktok":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://open.tiktokapis.com/v2/user/info/?fields=open_id,display_name,avatar_url", nil)
		if err != nil {
			return profile{}, "unavailable"
		}
		req.Header.Set("Authorization", "Bearer "+token.access)
		var reply struct {
			Data struct {
				User struct {
					ID      string `json:"open_id"`
					Name    string `json:"display_name"`
					Picture string `json:"avatar_url"`
				} `json:"user"`
			} `json:"data"`
			Error struct{ Code string } `json:"error"`
		}
		if !g.doJSON(req, &reply) || reply.Error.Code != "ok" {
			return profile{}, "unavailable"
		}
		user := reply.Data.User
		if user.ID != token.id {
			return profile{}, "identity_mismatch"
		}
		return profile{user.Name, user.Picture}, ""
	case "wechat":
		query := url.Values{"access_token": {token.access}, "openid": {token.id}, "lang": {"zh_CN"}}
		var user struct {
			ID      string `json:"openid"`
			Name    string `json:"nickname"`
			Picture string `json:"headimgurl"`
			Error   int    `json:"errcode"`
		}
		if !g.get(ctx, "https://api.weixin.qq.com/sns/userinfo", query, &user) || user.Error != 0 {
			return profile{}, "unavailable"
		}
		if user.ID != token.id {
			return profile{}, "identity_mismatch"
		}
		return profile{user.Name, user.Picture}, ""
	case "weibo":
		query := url.Values{"access_token": {token.access}, "uid": {token.id}}
		var user struct {
			ID      json.RawMessage `json:"id"`
			IDStr   string          `json:"idstr"`
			Name    string          `json:"screen_name"`
			Alias   string          `json:"name"`
			Picture string          `json:"avatar_large"`
			HD      string          `json:"avatar_hd"`
			Small   string          `json:"profile_image_url"`
			Error   int             `json:"error_code"`
		}
		if !g.get(ctx, "https://api.weibo.com/2/users/show.json", query, &user) || user.Error != 0 {
			return profile{}, "unavailable"
		}
		if user.IDStr == "" {
			user.IDStr = platformID(user.ID)
		}
		if user.IDStr != token.id {
			return profile{}, "identity_mismatch"
		}
		if user.Name == "" {
			user.Name = user.Alias
		}
		if user.Picture == "" {
			user.Picture = user.HD
		}
		if user.Picture == "" {
			user.Picture = user.Small
		}
		return profile{user.Name, user.Picture}, ""
	case "alipay":
		return g.alipayProfile(ctx, c, token)
	case "taobao":
		return g.taobaoProfile(ctx, c, token.taobaoNick)
	}
	return profile{}, "unavailable"
}

func (g *Gateway) douyinProfile(ctx context.Context, c Config, token platformToken) (profile, string) {
	const endpoint = "https://open.douyin.com/oauth/userinfo/"
	body, _ := json.Marshal(map[string]string{"access_token": token.access, "open_id": token.id})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return profile{}, "unavailable"
	}
	req.Header.Set("Content-Type", "application/json")
	type response struct {
		ErrNo json.Number `json:"err_no"`
		Data  struct {
			Code    json.Number `json:"error_code"`
			ID      string      `json:"open_id"`
			Client  string      `json:"client_key"`
			Name    string      `json:"nickname"`
			Picture string      `json:"avatar"`
		} `json:"data"`
	}
	var reply response
	status := g.jsonStatus(req, &reply)
	// Douyin specifies JSON but also publishes a form-encoded curl example.
	// Only retry this read on an explicit format error, within the same deadline.
	code := reply.ErrNo
	if code == "" || code == "0" {
		code = reply.Data.Code
	}
	if status == http.StatusUnsupportedMediaType || status == http.StatusOK && (code == "28001007" || code == "10002") {
		reply = response{}
		form := url.Values{"access_token": {token.access}, "open_id": {token.id}}
		if !g.post(ctx, endpoint, form, &reply) {
			return profile{}, "unavailable"
		}
	} else if status != http.StatusOK {
		return profile{}, "unavailable"
	}
	user := reply.Data
	// The public-info API uses both numeric and quoted zero codes.
	for _, code := range []json.Number{reply.ErrNo, user.Code} {
		switch code {
		case "", "0":
		case "28001014", "28001018", "28001019":
			return profile{}, "permission_denied"
		default:
			return profile{}, "unavailable"
		}
	}
	if reply.ErrNo == "" && user.Code == "" {
		return profile{}, "unavailable"
	}
	if user.ID != token.id || user.Client != "" && user.Client != c.AppID {
		return profile{}, "identity_mismatch"
	}
	return profile{user.Name, user.Picture}, ""
}
