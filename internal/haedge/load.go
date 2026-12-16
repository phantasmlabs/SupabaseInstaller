package haedge

import (
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// ServiceLoad contains cumulative counters for one Edge process. The Manager
// only uses differences from the same process and the same gateway layout.
type ServiceLoad struct {
	Success, Failed, Active uint64
}
type LoadSnapshot struct {
	Epoch           int64
	Rest, Functions ServiceLoad
}

type loadMeter struct {
	success, failed, active atomic.Uint64
}

func (m *loadMeter) snapshot() ServiceLoad {
	return ServiceLoad{Success: m.success.Load(), Failed: m.failed.Load(), Active: m.active.Load()}
}

func (e *Edge) serviceMeter(path string) *loadMeter {
	switch {
	case strings.HasPrefix(path, "/rest/v1/"):
		return &e.restLoad
	case strings.HasPrefix(path, "/functions/v1/") && path != "/functions/v1/health":
		return &e.functionLoad
	}
	return nil
}

// Preserve ResponseController's flush, deadline and hijack support. Ignore
// client validation/authentication errors, which don't represent demand.
type meteredResponse struct {
	http.ResponseWriter
	status int
}

func (w *meteredResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *meteredResponse) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *meteredResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}
func (w *meteredResponse) finish(m *loadMeter) {
	m.active.Add(^uint64(0))
	switch {
	case w.status == 0 || w.status == 429 || w.status >= 500:
		m.failed.Add(1)
	case w.status < 400:
		m.success.Add(1)
	}
}

// No remote HTTP metrics endpoint. A sample is only valid while all seats
// are healthy, not held, and the current writer lease is still usable.
func (e *Edge) loadSnapshot() *LoadSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if e.held != "" {
		return nil
	}
	for i := range len(e.seats) {
		if !e.healthy(e.seats[i:i+1], now) {
			return nil
		}
	}
	return &LoadSnapshot{Epoch: e.started, Rest: e.restLoad.snapshot(), Functions: e.functionLoad.snapshot()}
}

func (g *Group) Load() ([]LoadSnapshot, error) {
	var out []LoadSnapshot
	for _, s := range g.members {
		if s.load == nil || s.load.Epoch <= 0 || s.Held() != "" {
			return nil, invalid
		}
		out = append(out, *s.load)
	}
	if len(out) == 0 {
		return nil, invalid
	}
	return out, nil
}
