package nodes

import (
	"encoding/base64"
	"net/http"
	"strings"
	"supabase-manager/internal/nodeapi"
	"testing"
)

func TestStandbyKeyHeader(t *testing.T) {
	raw := strings.Repeat("b", 64)
	valid := base64.StdEncoding.EncodeToString([]byte(raw))
	for _, tc := range []struct {
		values     []string
		export, ok bool
	}{
		{nil, false, true}, {nil, true, false}, {[]string{valid}, true, true}, {[]string{valid}, false, false}, {[]string{valid, valid}, true, false}, {[]string{valid + "\n"}, true, false}, {[]string{"!!"}, true, false}, {[]string{"eA=="}, true, false},
	} {
		headers := http.Header{http.CanonicalHeaderKey(nodeapi.HAStandbyKeyHeader): tc.values}
		key, err := standbyKey(headers, tc.export)
		if (err == nil) != tc.ok || headers.Get(nodeapi.HAStandbyKeyHeader) != "" || tc.ok && tc.export && string(key) != raw || (!tc.ok || !tc.export) && len(key) != 0 {
			t.Fatal("unsafe export response")
		}
	}
}
