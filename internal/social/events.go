package social

import (
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

// Record only recognized operations, numeric status and fixed reason codes.
// Callback redirects can carry failures even when the HTTP status is 302.
type eventWriter struct {
	http.ResponseWriter
	status  int
	project string
	record  func(AuditEvent)
}

func (w *eventWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *eventWriter) finish(provider, path string, start time.Time) {
	reason := "ok"
	if w.status >= 400 {
		reason = "rejected"
	}
	if w.status >= 500 {
		reason = "unavailable"
	}
	if path == "/callback" && w.status == 302 {
		if location, err := url.Parse(w.Header().Get("Location")); err == nil {
			switch location.Query().Get("error") {
			case "access_denied":
				reason = "denied"
			case "server_error":
				reason = "platform_exchange_failed"
			case "temporarily_unavailable":
				reason = "capacity"
			}
		}
	}
	if w.record != nil && path != "/authorize" {
		w.record(AuditEvent{w.project, provider, path, reason, time.Since(start).Milliseconds()})
	}
	slog.Info("social authorization", "provider", provider, "stage", path, "status", w.status, "result", reason, "elapsed_ms", time.Since(start).Milliseconds())
}
