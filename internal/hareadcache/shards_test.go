package hareadcache

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func TestShardBuyOwnership(t *testing.T) {
	var shards CommerceShards
	for i := range shards {
		shards[i] = &Proxy{ready: true, policy: testPolicyFixture(), batch: &Batch{ctx: t.Context()}}
	}
	for digit := 0; digit < 16; digit++ {
		for _, sku := range []int{1, 42, 99, 100, 50000} {
			body := fmt.Sprintf(`{"sku":%d,"oid":"00000000-1234-1234-1234-00000000000%x"}`, sku, digit)
			w := httptest.NewRecorder()
			shards.ServeHTTP(w, batchRequest(body))
			want := 409
			if sku%2 == digit%2 {
				want = 503
			} // only the target's deliberately full lane
			if w.Code != want || shards[1-sku%2].batch.rejected.Load() != 0 || (shards[sku%2].batch.rejected.Swap(0) == 1) != (want == 503) {
				t.Fatalf("bad route %d %x: %d", sku, digit, w.Code)
			}
		}
	}
	for _, body := range []string{"", testBuyBody + testBuyBody, `{"sku":1,"sku":2}`} {
		w := httptest.NewRecorder()
		shards.ServeHTTP(w, batchRequest(body))
		if w.Code != 400 {
			t.Fatal("unexpected body admitted")
		}
	}
}

func TestShardWriterBudget(t *testing.T) {
	b := Batch{sharded: true, p6: true, protected: true}
	if b.sessions() != 1 || b.window(0) != batchWindow || b.window(3) <= batchWindow || b.window(32) != 8*time.Millisecond {
		t.Fatal("unexpected sharded write budget")
	}
}
