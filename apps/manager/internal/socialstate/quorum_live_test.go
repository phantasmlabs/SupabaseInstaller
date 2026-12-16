//go:build grantlab

package socialstate

import (
	"bytes"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/social"
)

// Only the disposable network aliases and certificates issued by grant_quorum.py.
func TestGrantCluster(t *testing.T) {
	c, _ := secrets.NewCipher(bytes.Repeat([]byte{3}, 32))
	open := func(epoch string) *quorum {
		q, err := openQuorum("https://dcs-a:2379,https://dcs-b:2379,https://dcs-c:2379", epoch, "/opt/lab/tls", c)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { q.Close() })
		return q
	}
	ctx := t.Context()
	q := open("0123456789abcdef0123456789abcdef")
	read := func(name string) string {
		b, err := os.ReadFile("/tmp/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	issue := func(name string) {
		k, err := q.Issue(ctx, "scope", "mock-subject", 5*time.Minute)
		if err != nil || k == "" {
			t.Fatal("issue", err)
		}
		if err = os.WriteFile("/tmp/"+name, []byte(k), 0600); err != nil {
			t.Fatal(err)
		}
	}
	switch os.Getenv("PHASE") {
	case "issue":
		if !q.Ready(ctx) {
			t.Fatal("quorum not ready")
		}
		issue("first")
	case "take":
		key := read("first")
		for _, attempt := range []struct {
			store *quorum
			scope string
		}{{q, "other"}, {open("1123456789abcdef0123456789abcdef"), "scope"}} {
			if v, err := attempt.store.Take(ctx, attempt.scope, key); v != "" || err != nil {
				t.Fatal("isolation", err)
			}
		}
		var n atomic.Int32
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				v, err := q.Take(ctx, "scope", key)
				if err != nil {
					t.Error(err)
				}
				if v == "mock-subject" {
					n.Add(1)
				}
			})
		}
		wg.Wait()
		if n.Load() != 1 {
			t.Fatal("expected one consume", n.Load())
		}
		issue("second")
	case "lost":
		if q.Ready(ctx) {
			t.Fatal("minority reported ready")
		}
		if _, err := q.Issue(ctx, "scope", "no", time.Minute); err == nil {
			t.Fatal("minority admitted issue")
		}
		if v, err := q.Take(ctx, "scope", read("second")); v != "" || err == nil {
			t.Fatal("minority returned grant")
		}
	case "recover":
		if v, err := q.Take(ctx, "scope", read("first")); v != "" || err != nil {
			t.Fatal("replay after election", err)
		}
		issue("recovered")
		if v, err := q.Take(ctx, "scope", read("recovered")); v != "mock-subject" || err != nil {
			t.Fatal("recovery", err)
		}
	default:
		t.Fatal("missing lab phase")
	}
}

func TestWorkerBridge(t *testing.T) {
	b := social.NewBridge(social.SocketPath)
	ctx := t.Context()
	const scope = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if os.Getenv("PHASE") == "issue" {
		k, e := b.Issue(ctx, scope, "takeover", time.Minute)
		if e != nil || k == "" || os.WriteFile("/tmp/pending", []byte(k), 0600) != nil {
			t.Fatal("issue failed")
		}
		return
	}
	raw, e := os.ReadFile("/tmp/pending")
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{"takeover", ""} {
		if v, e := b.Take(ctx, scope, string(raw)); e != nil || v != want {
			t.Fatal("handoff or replay failure", e)
		}
	}
}
