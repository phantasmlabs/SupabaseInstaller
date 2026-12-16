package social

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCallbackProbeFencesConfiguration(t *testing.T) {
	c := Config{Provider: "wechat", Generation: "v1", Enabled: true, ClientID: "client"}
	calls := 0
	h := CallbackHandler(http.NotFoundHandler(), func(context.Context, string, string) (Config, error) { return c, nil }, func(context.Context, string, Config) bool { calls++; return calls > 1 })
	req := httptest.NewRequest("GET", "/callback-ready/wechat/ha.project", nil)
	req.Header.Set("X-Callback-Scope", grantScope("ha.project", c, "/callback"))
	for _, want := range []int{503, 204, 409} {
		if want == 409 {
			c.Generation = "rotated"
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("got %d want %d", w.Code, want)
		}
	}
	if calls != 2 {
		t.Fatal("stale config reached probe")
	}
}

func TestWaitAuthStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	b := Bridge{client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		cancel()
		return nil, context.Canceled
	})}}
	if b.waitAuth(ctx, "ha.project", Config{Provider: "wechat"}) || calls != 1 {
		t.Fatal("unexpected retry")
	}
}

func TestCallbackRecoveryRequiresStableReads(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codes []int
		ok    bool
	}{
		{"healthy", []int{204}, true},
		{"intermittent", []int{503, 204, 503, 204, 204}, true},
		{"changed", []int{503, 204, 409}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			b := Bridge{client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if calls >= len(tc.codes) || r.Method != "GET" {
					t.Fatal("unexpected request")
				}
				code := tc.codes[calls]
				calls++
				return &http.Response{StatusCode: code, Body: http.NoBody}, nil
			})}}
			if got := b.waitForProbes(t.Context(), "ha.project", Config{Provider: "taobao"}, 0); got != tc.ok || calls != len(tc.codes) {
				t.Fatalf("ready=%v after %d calls", got, calls)
			}
		})
	}
}
