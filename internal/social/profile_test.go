package social

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDouyinOptionalProfile(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	c := Config{Provider: "douyin", AppID: "client", AppSecret: "private-secret"}
	const token = `{"data":{"error_code":0,"open_id":"private-id","access_token":"private-token"}}`
	for _, tc := range []struct {
		name, body, reason string
		want               profile
	}{
		{"old format", `{"data":{"open_id":"private-id","error_code":0,"nickname":"  雨 🌦  ","avatar":"//p3.douyinpic.com/a?x=1&y=2"}}`, "", profile{"雨 🌦", "https://p3.douyinpic.com/a?x=1&y=2"}},
		{"only nickname", `{"err_no":0,"data":{"open_id":"private-id","nickname":"private-name","avatar":"javascript:alert(1)"}}`, "missing_fields", profile{Name: "private-name"}},
		{"only avatar", `{"err_no":0,"data":{"open_id":"private-id","nickname":"bad\u0000name","avatar":"http://example.test/a"}}`, "missing_fields", profile{Picture: "https://example.test/a"}},
		{"wrong account", `{"err_no":0,"data":{"error_code":0,"open_id":"someone-else","nickname":"private-name"}}`, "identity_mismatch", profile{}},
		{"wrong app", `{"err_no":0,"data":{"open_id":"private-id","client_key":"other","nickname":"private-name"}}`, "identity_mismatch", profile{}},
		{"denied", `{"err_no":28001018,"err_msg":"private-error","data":{"error_code":"0","open_id":"private-id","nickname":"private-name"}}`, "permission_denied", profile{}},
		{"inner error", `{"err_no":0,"data":{"error_code":"28001018","open_id":"private-id","nickname":"private-name"}}`, "permission_denied", profile{}},
		{"no result code", `{"data":{"open_id":"private-id","nickname":"private-name"}}`, "unavailable", profile{}},
		{"bad JSON", `{bad`, "unavailable", profile{}},
		{"timeout", "", "unavailable", profile{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			g := New(nil, nil)
			calls := 0
			g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return mockJSON(token), nil
				}
				if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 3*time.Second {
					t.Fatal("profile request not time bounded")
				}
				if tc.body == "" {
					return nil, errors.New("timeout with private-token")
				}
				return mockJSON(tc.body), nil
			})
			got := g.exchange(context.Background(), c, "private-code")
			if calls != 2 || got.Subject != "client:private-id" || got.profile != tc.want {
				t.Fatalf("got %+v after %d calls", got, calls)
			}
			if strings.Contains(logs.String(), "private-") || !strings.Contains(logs.String(), tc.reason) {
				t.Fatal("unexpected or sensitive profile diagnostic")
			}
			if tc.want == (profile{}) && len(got.claims()) != 2 {
				t.Fatal("empty claims would replace existing metadata")
			}
		})
	}
}

func TestDouyinFormCompatibilityOnlyRetriesProfile(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnsupportedMediaType} {
		g := New(nil, nil)
		calls := 0
		g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			switch calls {
			case 1:
				return mockJSON(`{"data":{"error_code":0,"open_id":"alice","access_token":"once+only"}}`), nil
			case 2:
				response := mockJSON(`{"err_no":28001007,"data":{"nickname":"ignore"}}`)
				response.StatusCode = status
				return response, nil
			case 3:
				if r.URL.Path != "/oauth/userinfo/" || r.PostFormValue("open_id") != "alice" || r.PostFormValue("access_token") != "once+only" || len(r.PostForm) != 2 {
					t.Fatal("invalid form fallback")
				}
				return mockJSON(`{"data":{"error_code":0,"open_id":"alice","avatar":"https://p3.douyinpic.com/a"}}`), nil
			}
			t.Fatal("unexpected retry")
			return nil, nil
		})
		got := g.exchange(t.Context(), Config{Provider: "douyin", AppID: "app"}, "code")
		if got.Subject != "app:alice" || got.Name != "" || got.Picture == "" || calls != 3 {
			t.Fatal("profile encoding fallback failed")
		}
	}
}

func TestProfileGrantCompatibility(t *testing.T) {
	ctx := t.Context()
	store := fakeGrants{}
	g, peer := New(nil, store), New(nil, store)
	c := Config{Provider: "douyin", AppID: "app", ClientID: "client", Generation: "v1"}
	scope := func(stage string) string { return grantScope("p", c, stage) }
	subject := "app:12345"
	legacy, _ := store.Issue(ctx, scope("/userinfo"), subject, time.Minute)
	if got, err := peer.takeIdentity(ctx, scope, "/userinfo", legacy); err != nil || got.Subject != subject || len(got.claims()) != 2 {
		t.Fatal("legacy grant lost")
	}
	want := loginIdentity{Subject: subject, profile: profile{"小明", "https://cdn.example.test/abc?x=1&y=2"}}
	for _, stage := range []string{"/token", "/userinfo"} {
		key, err := g.issueIdentity(ctx, scope, stage, want)
		if err != nil || key == "" || strings.Contains(key, want.Subject) || strings.Contains(key, want.Name) || strings.Contains(key, "example.test") {
			t.Fatal("invalid profile ticket")
		}
		// Even a stripped ticket cannot be read as a subject by an old replica.
		if value, _ := store.Take(ctx, scope(stage), strings.TrimPrefix(key, profileKeyPrefix)); value != "" {
			t.Fatal("legacy replica could mistake a profile for a subject")
		}
		got, err := peer.takeIdentity(ctx, scope, stage, key)
		if err != nil || !maps.Equal(got.claims(), map[string]string{
			"id": subject, "sub": subject, "nickname": "小明", "name": "小明", "full_name": "小明",
			"avatar_url": want.Picture, "picture": want.Picture,
		}) {
			t.Fatal("profile lost in handoff")
		}
		if replay, _ := g.takeIdentity(ctx, scope, stage, key); replay.Subject != "" {
			t.Fatal("profile ticket replayed")
		}
	}
}

func TestWeiboProfileUsesExactUID(t *testing.T) {
	const id = "9007199254740993"
	c := Config{Provider: "weibo", AppID: "123456"}
	for _, user := range []struct{ body, name, picture string }{
		{`{"id":9007199254740993,"screen_name":"昵称","avatar_large":"https://example.test/a","profile_image_url":"https://example.test/b"}`, "昵称", "https://example.test/a"},
		{`{"idstr":"9007199254740993","screen_name":"B","profile_image_url":"https://example.test/b"}`, "B", "https://example.test/b"},
		{`{"id":9007199254740992,"screen_name":"other"}`, "", ""},
	} {
		g := New(nil, nil)
		g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/oauth2/access_token" {
				return mockJSON(`{"access_token":"t","uid":9007199254740993}`), nil
			}
			if r.Method != "GET" || r.URL.Host != "api.weibo.com" || r.URL.Path != "/2/users/show.json" || r.URL.Query().Get("uid") != id || r.URL.Query().Get("access_token") != "t" {
				t.Fatal("wrong Weibo profile request")
			}
			return mockJSON(user.body), nil
		})
		got := g.exchange(t.Context(), c, "code")
		if got.Subject != c.AppID+":"+id || got.Name != user.name || got.Picture != user.picture {
			t.Fatalf("unexpected profile %+v", got)
		}
	}
}

func TestTaobaoNickAndSignedAvatar(t *testing.T) {
	c := Config{Provider: "taobao", AppID: "123456", AppSecret: "private"}
	for _, picture := range []string{"https://img.alicdn.com/a.jpg", ""} {
		g := New(nil, nil)
		g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "oauth.taobao.com" {
				return mockJSON(`{"access_token":"t","taobao_user_id":"1234","taobao_user_nick":"%E5%B0%8F%E7%88%B1+a%2Bb%3D"}`), nil
			}
			if r.Method != "POST" || r.URL.String() != "https://eco.taobao.com/router/rest" || r.ParseForm() != nil || r.PostForm.Has("session") || r.PostForm.Get("nick") != "小爱+a+b=" {
				t.Fatal("wrong TOP profile request")
			}
			mac := hmac.New(sha256.New, []byte(c.AppSecret))
			mac.Write([]byte("app_key123456formatjsonmethodtaobao.user.avatar.getnick小爱+a+b=sign_methodhmac-sha256timestamp" + r.PostForm.Get("timestamp") + "v2.0"))
			if r.PostForm.Get("sign") != strings.ToUpper(hex.EncodeToString(mac.Sum(nil))) {
				t.Fatal("invalid TOP signature")
			}
			if picture == "" {
				return mockJSON(`{"error_response":{"code":15}}`), nil
			}
			return mockJSON(`{"user_avatar_get_response":{"avatar":"` + picture + `"}}`), nil
		})
		got := g.exchange(t.Context(), c, "code")
		if got.Subject != c.AppID+":1234" || got.Name != "小爱+a+b=" || got.Picture != picture {
			t.Fatalf("unexpected profile %+v", got)
		}
	}
}
