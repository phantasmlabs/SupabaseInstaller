package haedge

import (
	"context"
	"net/http"
	"time"
)

// Each accepted request needs one timestamp in the rolling window.
const MaxProjectRPS = 1_000_000

// Limits are per Edge process. Zero keeps the corresponding cap disabled.
// Waiters take no capacity and do not select an upstream until admitted.
type Limits struct {
	MaxInflight, MaxPerSeat, MaxQueue, MaxRPS int
	QueueTimeout                              time.Duration
	ProbeAuth, ProbeStorage                   bool
}

func (l Limits) Valid() bool {
	return l.MaxRPS >= 0 && l.MaxRPS <= MaxProjectRPS && l.MaxInflight >= 0 && l.MaxPerSeat >= 0 && l.MaxQueue >= 0 && l.QueueTimeout >= 0 &&
		(l.MaxQueue == 0) == (l.QueueTimeout == 0) && (l.MaxQueue == 0 || l.MaxInflight > 0 || l.MaxPerSeat > 0)
}

// selectSeat runs under mu, shared with hold and release. Readiness checks
// ignore saturation so a burst cannot evict an otherwise healthy endpoint.
func (e *Edge) selectSeat(now time.Time, ready bool, ranking string) (string, int) {
	ranking = e.balanceRanking(now, ranking)
	healthy := false
	for offset := range len(e.seats) {
		i := (e.index + offset) % len(e.seats)
		seat := e.seats[i : i+1]
		if ranking != "" {
			seat = ranking[offset : offset+1]
		}
		if seat == e.held || !e.healthy(seat, now) {
			continue
		}
		healthy = true
		if !ready {
			if (e.limits.MaxInflight > 0 && e.inflight >= e.limits.MaxInflight) || e.seatFull(seat) {
				continue
			}
			if ranking == "" {
				e.index = (i + 1) % len(e.seats)
			}
			e.inflight++
			e.active[seat]++
		}
		return seat, http.StatusOK
	}
	if healthy {
		return "", http.StatusTooManyRequests
	}
	return "", http.StatusServiceUnavailable
}

// Only wake the head. If there is spare capacity it wakes its successor.
// No upstream is reserved by the notification, including across a drain.
func (e *Edge) wake() {
	if first := e.waiters.Front(); first != nil {
		select {
		case first.Value.(chan struct{}) <- struct{}{}:
		default:
		}
	}
}

func (e *Edge) admit(ctx context.Context, ready bool) (string, int) {
	return e.admitRanked(ctx, ready, "")
}

func (e *Edge) admitRanked(ctx context.Context, ready bool, ranking string) (string, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ready {
		return e.selectSeat(time.Now(), true, "")
	}
	if ctx.Err() != nil {
		return "", 0
	}
	if e.waiters.Len() == 0 {
		seat, status := e.selectSeat(time.Now(), false, ranking)
		if status != http.StatusTooManyRequests {
			return seat, status
		}
	}
	if e.waiters.Len() >= e.limits.MaxQueue {
		return "", http.StatusTooManyRequests
	}
	notify := make(chan struct{}, 1)
	ticket := e.waiters.PushBack(notify)
	defer func() {
		head := ticket == e.waiters.Front()
		e.waiters.Remove(ticket)
		if head {
			e.wake()
		}
	}()
	deadline := time.Now().Add(e.limits.QueueTimeout)
	timer := time.NewTimer(e.limits.QueueTimeout)
	defer timer.Stop()
	for {
		e.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-notify:
		}
		e.mu.Lock()
		if ctx.Err() != nil {
			return "", 0
		}
		now := time.Now()
		if !now.Before(deadline) {
			return "", http.StatusTooManyRequests
		}
		if ticket == e.waiters.Front() {
			seat, status := e.selectSeat(now, false, ranking)
			if status != http.StatusTooManyRequests {
				return seat, status
			}
		}
	}
}

func (e *Edge) finish(seat string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.active[seat]--
	e.inflight--
	e.wake()
}

// allow records only dispatched work. The oldest of the last N requests
// must be at least one second old before its slot can be reused. Rejections
// never extend the window. The caller holds the Edge lock.
type dispatchWindow struct {
	sent []time.Time
	next int
}

func (w *dispatchWindow) allow(now time.Time, limit int) bool {
	if limit == 0 {
		return true
	}
	if w.sent == nil {
		w.sent = make([]time.Time, limit)
	}
	if now.Sub(w.sent[w.next]) < time.Second {
		return false
	}
	w.sent[w.next] = now
	w.next = (w.next + 1) % limit
	return true
}

// UpdateAdmission applies a new local concurrency and queue policy without
// resetting project rate history, existing permits, drains or queue deadlines.
func (e *Edge) UpdateAdmission(l Limits) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !l.Valid() || l.MaxRPS != e.limits.MaxRPS || l.ProbeAuth != e.limits.ProbeAuth || l.ProbeStorage != e.limits.ProbeStorage {
		return invalid
	}
	e.limits.MaxInflight, e.limits.MaxPerSeat = l.MaxInflight, l.MaxPerSeat
	e.limits.MaxQueue, e.limits.QueueTimeout = l.MaxQueue, l.QueueTimeout
	e.wake()
	return nil
}
