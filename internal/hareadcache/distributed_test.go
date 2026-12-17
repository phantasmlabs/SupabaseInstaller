package hareadcache

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestMemoExactBearerAndSecond(t *testing.T) {
	policy := testPolicyFixture()
	c := New(t.Context(), &url.URL{}, policy, "memo", time.Second, nil)
	c.EnableP6()
	auth := policyToken(policy.Secret, policyHeader, policyClaims)
	if c.subject(auth, 100) != "user-a" || c.subject(auth, 100) != "user-a" ||
		c.subject(auth+"X", 100) != "" || c.subject(auth, 99) != "" || c.subject(auth, 200) != "" {
		t.Fatal("incorrect authorization")
	}
	req := policyRequest(policy)
	if _, ok := policy.key(req, time.Unix(100, 0), c.subject); !ok {
		t.Fatal("unexpected miss")
	}
	req.Header.Set("Cookie", "unsafe")
	if _, ok := policy.key(req, time.Unix(100, 0), c.subject); ok {
		t.Fatal("shape bypassed")
	}
	other := policyToken(policy.Secret, policyHeader, strings.ReplaceAll(policyClaims, "user-a", "user-b"))
	if c.subject(other, 100) != "user-b" {
		t.Fatal("identity crossed sessions")
	}
}

func TestP6LocalInvalidation(t *testing.T) {
	c, get := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[{"id":1}]`))
	})
	c.EnableP6()
	for range 2 {
		if get() != 200 || get() != 200 {
			t.Fatal("failed local cache")
		}
		c.Invalidate("1")
	}
	if c.miss.Load() != 2 || c.local.Load() != 2 {
		t.Fatal("stale local hit")
	}
}

// Point SBI_TEST_REDIS at an ephemeral local Redis. Keys use a unique
// namespace and expire automatically, no FLUSH or external credentials.
func TestDistributedLeaseRedis(t *testing.T) {
	addr := os.Getenv("SBI_TEST_REDIS")
	if addr == "" {
		t.Skip("set SBI_TEST_REDIS to a disposable loopback Redis")
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		t.Fatal("loopback required")
	}
	db := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1})
	defer db.Close()
	ctx := t.Context()
	policy := testPolicyFixture()
	a, b := New(ctx, &url.URL{}, policy, "test", time.Second, db), New(ctx, &url.URL{}, policy, "test", time.Second, db)
	a.EnableP6()
	b.EnableP6()
	a.Ready(true)
	b.Ready(true)
	key := a.namespace + time.Now().UTC().Format("20060102150405.000000000")
	_, token := a.claim(ctx, key)
	if token == "" {
		t.Fatalf("lease not acquired: %v", db.Ping(ctx).Err())
	}
	p := &page{At: time.Now().UnixNano(), IDs: []string{"2"}, Body: []byte(`[{"id":2}]`)}
	wire, _ := json.Marshal(p)
	signed := append(a.mac(key, wire), wire...)
	publish := func() { a.publish(ctx, put{key: key, p: p, lease: token}, signed, time.Second) }
	done := make(chan struct{})
	go func() { defer close(done); time.Sleep(time.Millisecond); publish() }()
	got, lease := b.claim(ctx, key)
	<-done
	if got == nil || lease != "" || got.At != p.At {
		t.Fatal("peer page not shared")
	}
	b.Invalidate("2")
	got, next := b.claim(ctx, key)
	if got != nil || next == "" || next == token {
		t.Fatal("stale peer reused after invalidation")
	}
	publish()
	if db.Get(ctx, key).Val() != next {
		t.Fatal("late publisher replaced newer lease")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if p, token := a.claim(cancelCtx, key); p != nil || token != "" {
		t.Fatal("accepted canceled lease")
	}
	if got, token := a.claim(ctx, key); got != nil || token != "" || a.peerTimeout.Load() != 1 {
		t.Fatal("unbounded wait or stolen lease")
	}
	b.Ready(false)
	if b.decode(key, signed) != nil {
		t.Fatal("accepted disconnected page")
	}
	signed[0] ^= 0xff
	if a.decode(key, signed) != nil {
		t.Fatal("tampered page accepted")
	}
}
