package haedge

import (
	"context"
	"sync"
	"time"
)

const healthLifetime = 8 * time.Second

type healthSample struct {
	// Only a continuous writer permit can carry application readiness
	// across scans. Reacquiring the same seat creates a new permit too.
	permit    context.Context
	checked   time.Time
	successes int
}

// The first clean startup sample admits a seat. A failed or expired
// observation requires two consecutive successes before routing resumes.
func (e *Edge) healthy(seat string, now time.Time) bool {
	s := e.health[seat]
	return e.writerReady(now) && (e.writer == nil || s.permit == e.writer.permit) && s.successes >= 2 && now.Sub(s.checked) < healthLifetime
}

func (e *Edge) refresh(ctx context.Context) {
	e.scans.Lock()
	defer e.scans.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var permit context.Context
	if e.writer != nil {
		e.mu.Lock()
		permit = e.writer.permit
		e.mu.Unlock()
	}
	var wg sync.WaitGroup
	for _, member := range e.seats {
		seat := string(member)
		wg.Go(func() {
			ok := e.probe(ctx, seat) && ctx.Err() == nil
			e.mu.Lock()
			defer e.mu.Unlock()
			now := time.Now()
			// Discard probes begun before writer confirmation or returned
			// after a revocation, even if another writer is already ready.
			if e.writer != nil && (permit == nil || permit != e.writer.permit || !e.writerReady(now)) {
				return
			}
			prev := e.health[seat]
			s := healthSample{checked: now, permit: permit}
			if ok {
				s.successes = 1
				if prev.checked.IsZero() || prev.permit == permit && prev.successes > 0 && now.Sub(prev.checked) < healthLifetime {
					s.successes = 2
				}
			}
			e.health[seat] = s
			e.wake()
		})
	}
	wg.Wait()
}

// StartHealth completes a first pass before the listener opens. A slow
// endpoint cannot block the HTTP path or cause overlapping probe rounds.
func (e *Edge) StartHealth(ctx context.Context) {
	if e.writer != nil {
		go e.watchWriter(ctx)
	}
	if e.realtime != nil {
		go func() {
			tick := time.NewTicker(2 * time.Second)
			defer tick.Stop()
			for {
				e.refreshRealtime(ctx)
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		}()
	}
	e.refresh(ctx)
	go func() {
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				e.refresh(ctx)
			}
		}
	}()
}
