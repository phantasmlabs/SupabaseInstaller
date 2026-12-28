package nodeapi

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"supabase-manager/internal/nodeidentity"
)

const (
	HAChallengeHeader = "X-HA-Challenge"
	HAReceiptHeader   = "X-HA-Receipt"
)

func receipt(operation, challenge string, capabilities []string, body []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "supabase-manager/ha/%s/v1\x00%s\x00%s\x00", operation, challenge, strings.Join(capabilities, "\x00"))
	h.Write(body)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func SingleHeader(header http.Header, key, want string) bool {
	values := header.Values(key)
	return len(values) == 1 && values[0] == want
}

func loginHandler(id string, generation int64, capabilities []string, root string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		challenge := r.Header.Get(HAChallengeHeader)
		if !SingleHeader(r.Header, IDHeader, id) || !SingleHeader(r.Header, GenerationHeader, strconv.FormatInt(generation, 10)) ||
			!SingleHeader(r.Header, HAChallengeHeader, challenge) || !nodeidentity.ValidFingerprint(challenge) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.RawPath != "" || r.URL.RawQuery != "" || !SingleHeader(r.Header, "Content-Type", "application/json") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		limit := int64(16 << 10)
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		defer clear(body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		loginEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
	}
}
