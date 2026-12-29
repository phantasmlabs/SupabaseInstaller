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

// Platform credentials live only for the duration of the callback. They are
// never part of the grant passed to another replica or the GoTrue response.
type platformToken struct {
	id, access string
	taobaoNick string
	alipayUID  string
}

func (g *Gateway) exchangeToken(ctx context.Context, c Config, code string) platformToken {
	switch c.Provider {
	case "wechat":
		values := url.Values{"appid": {c.AppID}, "secret": {c.AppSecret}, "code": {code}, "grant_type": {"authorization_code"}}
		var info struct {
			OpenID      string `json:"openid"`
			AccessToken string `json:"access_token"`
			ErrCode     int    `json:"errcode"`
		}
		if !g.get(ctx, "https://api.weixin.qq.com/sns/oauth2/access_token", values, &info) || info.ErrCode != 0 {
			return platformToken{}
		}
		return platformToken{id: info.OpenID, access: info.AccessToken}
	case "alipay":
		return g.alipay(ctx, c, code)
	case "douyin", "tiktok":
		form := url.Values{"client_key": {c.AppID}, "client_secret": {c.AppSecret}, "grant_type": {"authorization_code"}, "code": {code}}
		type credentials struct {
			OpenID string `json:"open_id"`
			Token  string `json:"access_token"`
		}
		var result credentials
		if c.Provider == "douyin" {
			var reply struct {
				Data struct {
					credentials
					ErrorCode json.Number `json:"error_code"`
				} `json:"data"`
			}
			if !g.post(ctx, "https://open.douyin.com/oauth/access_token/", form, &reply) || reply.Data.ErrorCode != "0" {
				return platformToken{}
			}
			result = reply.Data.credentials
		} else {
			form.Set("redirect_uri", c.Base+"/callback")
			var reply struct {
				credentials
				Error string `json:"error"`
			}
			if !g.post(ctx, "https://open.tiktokapis.com/v2/oauth/token/", form, &reply) || reply.Error != "" {
				return platformToken{}
			}
			result = reply.credentials
		}
		return platformToken{id: result.OpenID, access: result.Token}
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
			TaobaoNick  json.RawMessage `json:"taobao_user_nick"`
			Error       string          `json:"error"`
		}
		if !g.post(ctx, endpoint, form, &response) || response.AccessToken == "" || response.Error != "" {
			return platformToken{}
		}
		raw := response.UID
		var nick string
		if c.Provider == "taobao" {
			raw = response.TaobaoID
			_ = json.Unmarshal(response.TaobaoNick, &nick)
		}
		subject := platformID(raw)
		if subject == "0" {
			return platformToken{}
		}
		return platformToken{id: subject, access: response.AccessToken, taobaoNick: nick}
	}
	return platformToken{}
}

// Never round numeric identifiers through float64 or fall back to nicknames.
func platformID(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

func (g *Gateway) get(ctx context.Context, endpoint string, values url.Values, out any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+values.Encode(), nil)
	return err == nil && g.doJSON(req, out)
}

func (g *Gateway) post(ctx context.Context, endpoint string, form url.Values, out any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return g.doJSON(req, out)
}

func (g *Gateway) doJSON(req *http.Request, out any) bool {
	return g.jsonStatus(req, out) == http.StatusOK
}

func (g *Gateway) jsonStatus(req *http.Request, out any) int {
	res, err := g.client.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(out) != nil {
		return 0
	}
	return res.StatusCode
}
