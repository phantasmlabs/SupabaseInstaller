package authadmin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Only operator-bound private Storage instances can receive service credentials.
var storageSegment = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_. -]{0,190}$`)

func (s *Service) ClusterStorage(ctx context.Context, id, method, bucket, key string, upload io.Reader) (*http.Response, error) {
	invalid := errors.New("storage request unavailable")
	if !s.k3sReady(ctx, id) || s.k3s.binding.StorageIP == "" {
		return nil, invalid
	}
	path := "/bucket"
	content := "application/json"
	var body io.Reader
	if bucket != "" {
		if !storageSegment.MatchString(bucket) {
			return nil, invalid
		}
		if key == "" {
			if method != "GET" {
				return nil, invalid
			}
			method = "POST"
			path = "/object/list/" + url.PathEscape(bucket)
			body = strings.NewReader(`{"prefix":"","limit":100,"sortBy":{"column":"name","order":"asc"}}`)
		} else {
			if !storageSegment.MatchString(key) || (method != "GET" && method != "POST") {
				return nil, invalid
			}
			path = "/object/" + url.PathEscape(bucket) + "/" + url.PathEscape(key)
			content = "application/octet-stream"
			body = upload
		}
	} else if method != "GET" || key != "" {
		return nil, invalid
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+s.k3s.binding.StorageIP+":5000"+path, body)
	if err != nil {
		return nil, invalid
	}
	req.Header.Set("Authorization", "Bearer "+string(s.k3s.token))
	req.Header.Set("apikey", string(s.k3s.token))
	req.Header.Set("Content-Type", content)
	return s.k3s.client.Do(req)
}
