package social

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

func (g *Gateway) taobaoProfile(ctx context.Context, c Config, nick string) (profile, string) {
	// TOP may percent-encode taobao_user_nick. Preserve literal '+' in
	// mixed nicks, which are the input to taobao.user.avatar.get.
	if decoded, err := url.PathUnescape(nick); err == nil && utf8.ValidString(decoded) {
		nick = decoded
	}
	if nick == "" || len(nick) > 256 {
		return profile{}, "missing_fields"
	}
	form := url.Values{
		"method": {"taobao.user.avatar.get"}, "nick": {nick}, "app_key": {c.AppID},
		"sign_method": {"hmac-sha256"}, "format": {"json"}, "v": {"2.0"},
		"timestamp": {time.Now().In(time.FixedZone("CST", 8*3600)).Format(time.DateTime)},
	}
	mac := hmac.New(sha256.New, []byte(c.AppSecret))
	for _, key := range slices.Sorted(maps.Keys(form)) {
		mac.Write([]byte(key + form.Get(key)))
	}
	form.Set("sign", strings.ToUpper(hex.EncodeToString(mac.Sum(nil))))
	var reply struct {
		Data struct {
			Picture string `json:"avatar"`
		} `json:"user_avatar_get_response"`
	}
	if !g.post(ctx, "https://eco.taobao.com/router/rest", form, &reply) || reply.Data.Picture == "" {
		return profile{Name: nick}, "unavailable"
	}
	return profile{nick, reply.Data.Picture}, ""
}
