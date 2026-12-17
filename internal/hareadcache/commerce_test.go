package hareadcache

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCommerceOverlay(t *testing.T) {
	c, _ := exerciseCache(t, func(http.ResponseWriter, *http.Request) {})
	c.EnableCommerce(24, 16)
	// Model a page fetched after the last reset, even on coarse clocks.
	c.reset = time.Now().Add(-time.Second).UnixNano()
	p := &page{At: time.Now().UnixNano(), Header: http.Header{}, Body: []byte(`[{"id":1,"stock":10},{"id":2,"stock": 9}]`), IDs: []string{"1", "2"}}
	if !c.remember("key", p) {
		t.Fatal("not admitted")
	}
	c.Stock("1", 0)
	c.Stock("2", 110)
	w := httptest.NewRecorder()
	c.deliver(w, p)
	if w.Body.String() != `[{"id":1,"stock":0},{"id":2,"stock": 110}]` || string(p.Body) != `[{"id":1,"stock":10},{"id":2,"stock": 9}]` {
		t.Fatal(w.Body)
	}
	c.Invalidate("")
	if v, _ := c.lookup("key"); v != nil || len(c.stock) != 0 {
		t.Fatal("static reset")
	}
	c.Ready(false)
	c.Stock("1", 100)
	if len(c.stock) != 0 {
		t.Fatal("offline update")
	}
	for _, b := range []string{`[{"stock":"11"}]`, `[{"stock":-1}]`, `[{"stock":1.5}]`, `[{"a":{"stock":3}}]`, `[{"stock":2,"stock":3}]`} {
		if stockSpans([]byte(b), 1) != nil {
			t.Fatal(b)
		}
	}
}

func TestCommerceP6OverlaySnapshot(t *testing.T) {
	c := &Proxy{ready: true, orders: newOrderCache(), stock: map[string]int64{"1": 0, "3": 42}}
	c.EnableP6()
	p := &page{Body: []byte(`[{"stock":1},{"stock":2},{"stock":3}]`), IDs: []string{"1", "2", "3"}}
	p.spans = stockSpans(p.Body, 3)
	w := httptest.NewRecorder()
	c.deliver(w, p)
	if w.Body.String() != `[{"stock":0},{"stock":2},{"stock":42}]` {
		t.Fatal(w.Body)
	}
}
