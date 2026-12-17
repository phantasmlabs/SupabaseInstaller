package social

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var appIDPatterns = map[string]*regexp.Regexp{
	"douyin": regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`),
	"tiktok": regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`),
	"wechat": regexp.MustCompile(`^wx[a-zA-Z0-9]{8,62}$`),
	"weibo":  regexp.MustCompile(`^[0-9]{1,32}$`),
	"taobao": regexp.MustCompile(`^[a-zA-Z0-9]{1,64}$`),
	"alipay": regexp.MustCompile(`^[0-9]{16}$`),
}

func (c Config) Valid() bool {
	pattern := appIDPatterns[c.Provider]
	if pattern == nil || !pattern.MatchString(c.AppID) || c.AppSecret == "" {
		return false
	}
	if c.Provider == "alipay" {
		priv, pub, _ := c.keys()
		return priv != nil && pub != nil
	}
	return len(c.AppSecret) <= 256 && !strings.ContainsAny(c.AppSecret, " \t\r\n")
}

func (c Config) authorize(state string) string {
	params := url.Values{"redirect_uri": {c.Base + "/callback"}, "state": {state}}
	switch c.Provider {
	case "wechat":
		params.Set("appid", c.AppID)
		params.Set("response_type", "code")
		params.Set("scope", "snsapi_login")
		return "https://open.weixin.qq.com/connect/qrconnect?" + params.Encode() + "#wechat_redirect"
	case "alipay":
		params.Set("app_id", c.AppID)
		params.Set("scope", "auth_user")
		return "https://openauth.alipay.com/oauth2/publicAppAuthorize.htm?" + params.Encode()
	case "douyin", "tiktok":
		params.Set("client_key", c.AppID)
		params.Set("response_type", "code")
		if c.Provider == "douyin" {
			params.Set("scope", "user_info")
			return "https://open.douyin.com/platform/oauth/connect?" + params.Encode()
		}
		params.Set("scope", "user.info.basic")
		return "https://www.tiktok.com/v2/auth/authorize/?" + params.Encode()
	case "weibo", "taobao":
		params.Set("client_id", c.AppID)
		params.Set("response_type", "code")
		if c.Provider == "weibo" {
			return "https://api.weibo.com/oauth2/authorize?" + params.Encode()
		}
		return "https://oauth.taobao.com/authorize?" + params.Encode()
	}
	return ""
}

func (g *Gateway) exchange(ctx context.Context, c Config, code string) string {
	switch c.Provider {
	case "wechat":
		return g.wechat(ctx, c, code)
	case "alipay":
		return g.alipay(ctx, c, code)
	case "douyin", "tiktok":
		form := url.Values{"client_key": {c.AppID}, "client_secret": {c.AppSecret}, "grant_type": {"authorization_code"}, "code": {code}}
		type identity struct {
			OpenID string `json:"open_id"`
			Token  string `json:"access_token"`
		}
		var result identity
		if c.Provider == "douyin" {
			var reply struct {
				Data struct {
					identity
					ErrorCode *int `json:"error_code"`
				} `json:"data"`
			}
			if !g.post(ctx, "https://open.douyin.com/oauth/access_token/", form, &reply) || reply.Data.ErrorCode == nil || *reply.Data.ErrorCode != 0 {
				return ""
			}
			result = reply.Data.identity
		} else {
			form.Set("redirect_uri", c.Base+"/callback")
			var reply struct {
				identity
				Error string `json:"error"`
			}
			if !g.post(ctx, "https://open.tiktokapis.com/v2/oauth/token/", form, &reply) || reply.Error != "" {
				return ""
			}
			result = reply.identity
		}
		if result.Token == "" || result.OpenID == "" || len(result.OpenID) > 256 || strings.ContainsAny(result.OpenID, " \t\r\n") {
			return ""
		}
		return c.AppID + ":" + result.OpenID
	case "taobao", "weibo":
		endpoint := "https://api.weibo.com/oauth2/access_token"
		if c.Provider == "taobao" {
			endpoint = "https://oauth.taobao.com/token"
		}
		form := url.Values{"client_id": {c.AppID}, "client_secret": {c.AppSecret}, "grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {c.Base + "/callback"}}
		var response struct {
			AccessToken string          `json:"access_token"`
			UID         json.RawMessage `json:"uid"`
			TaobaoID    json.RawMessage `json:"taobao_user_id"`
			Error       string          `json:"error"`
		}
		if !g.post(ctx, endpoint, form, &response) || response.AccessToken == "" || response.Error != "" {
			return ""
		}
		raw := response.UID
		if c.Provider == "taobao" {
			raw = response.TaobaoID
		}
		// Never round numeric identifiers through float64 or fall back to nicknames.
		var subject string
		if json.Unmarshal(raw, &subject) != nil {
			var n json.Number
			if json.Unmarshal(raw, &n) != nil {
				return ""
			}
			subject = n.String()
		}
		if subject == "" || subject == "0" || len(subject) > 256 {
			return ""
		}
		return c.AppID + ":" + subject
	}
	return ""
}

func (g *Gateway) post(ctx context.Context, endpoint string, form url.Values, out any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := g.client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == 200 && json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(out) == nil
}
