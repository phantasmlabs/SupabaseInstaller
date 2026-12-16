package hareadcache

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// Only retry a validated, bodyless eventual catalog read explicitly declined
// by the replica freshness check. Never replay writes or generic 503s. Keep
// the singleflight reservation but release the origin permit during backoff.
func (c *Proxy) catalogFetch(req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		res, err := c.transport.RoundTrip(req.Clone(req.Context()))
		if err != nil || c.pool == nil || req.Method != http.MethodGet || attempt >= 2 || res.StatusCode != 503 || res.ContentLength < 1 || res.ContentLength > 1024 || res.Header.Get("Retry-After") != "" {
			return res, err
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 1025))
		res.Body.Close()
		if err != nil {
			return nil, err
		}
		res.Body = io.NopCloser(bytes.NewReader(body))
		var failure struct{ Code, Message string }
		if json.Unmarshal(body, &failure) != nil || failure.Code != "PT503" || failure.Message != "Replica read unavailable" {
			return res, nil
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(time.Duration(25+50*attempt) * time.Millisecond):
		}
		c.mu.Lock()
		ready := c.ready
		c.mu.Unlock()
		if !ready {
			return res, nil
		}
		c.guardRetries.Add(1)
	}
}
