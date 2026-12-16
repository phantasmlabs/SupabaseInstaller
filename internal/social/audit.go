package social

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"supabase-manager/internal/contracts"
)

type AuditEvent struct {
	Project  string `json:"project"`
	Provider string `json:"provider"`
	Stage    string `json:"stage"`
	Result   string `json:"result"`
	Elapsed  int64  `json:"elapsedMs"`
}

func (e AuditEvent) Valid() bool {
	if !validID(e.Project) || contracts.SocialProviderName(e.Provider) == "" || e.Elapsed < 0 || e.Elapsed > 300000 {
		return false
	}
	switch e.Stage {
	case "/callback":
		switch e.Result {
		case "ok", "denied", "platform_exchange_failed", "capacity", "rejected", "unavailable":
			return true
		}
	case "/userinfo", "/token":
		return e.Result == "ok" || e.Result == "rejected" || e.Result == "unavailable"
	}
	return false
}

// This endpoint is mounted only on the Manager's private Unix socket.
func AuditHandler(base http.Handler, record func(context.Context, AuditEvent) error) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", base)
	mux.HandleFunc("POST /audit", func(w http.ResponseWriter, r *http.Request) {
		var event AuditEvent
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&event) != nil || !event.Valid() {
			w.WriteHeader(400)
			return
		}
		if record(r.Context(), event) != nil {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	})
	return mux
}

func (b *Bridge) record(event AuditEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	body, _ := json.Marshal(event)
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://manager/audit", bytes.NewReader(body))
	res, err := b.client.Do(req)
	if err == nil {
		defer res.Body.Close()
		if res.StatusCode == 204 {
			return
		}
	}
	slog.Warn("social audit unavailable", "provider", event.Provider)
}
