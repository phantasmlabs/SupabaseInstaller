package hareadcache

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// CommerceShards is a closed, opt-in API. Never fall through to an arbitrary
// PostgREST instance for unrecognized queries or unvalidated writes.
type CommerceShards [2]*Proxy

func (s CommerceShards) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/rest/v1/sbi_orders":
		ServeShardOrders(w, r, s[:])
		return
	case "/rest/v1/sbi_products":
		key, ok := catalogPage(r.URL.RawQuery)
		if ok && s[0].policy.mayRead(r, "sbi_products") {
			cat, _, _ := strings.Cut(key, ":")
			n, err := strconv.Atoi(cat)
			if err == nil && n >= 0 && n < 100 {
				s[n%2].ServeHTTP(w, r)
				return
			}
		}
	case "/rest/v1/rpc/sbi_buy":
		if r.Method == http.MethodPost && r.Body != nil && r.ContentLength > 0 && r.ContentLength <= 128 {
			b, err := io.ReadAll(io.LimitReader(r.Body, 129))
			r.Body.Close()
			m := buyBody.FindSubmatch(b)
			if err == nil && int64(len(b)) == r.ContentLength && m != nil && decimalInRange(string(m[1]), 2147483647) {
				sku, _ := strconv.Atoi(string(m[1]))
				digit, _ := strconv.ParseUint(string(m[2][35]), 16, 4)
				if int(digit%2) != sku%2 {
					http.Error(w, "order ID shard mismatch", 409)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(b))
				if !s[sku%2].serveBatch(w, r) {
					http.Error(w, "shard unavailable", 503)
				}
				return
			}
		}
	}
	http.Error(w, "unsupported shard request", 400)
}
