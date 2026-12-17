package hareadcache

import (
	"container/list"
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

// Limits applies independent admission to origin calls. Cache hits and
// followers of a coalesced miss do not consume origin capacity.
type Limits struct {
	resources   *shardResources
	read, write *lane
}

const (
	maxWaiting   = 256
	maxQueueTime = time.Second
	sampleWindow = 100 * time.Millisecond
)

type LimitStats struct {
	Admitted       uint64 `json:"admitted"`
	WaitMicros     uint64 `json:"wait_us"`
	UpstreamMicros uint64 `json:"upstream_us"`
	Completed      uint64 `json:"completed"`
	Limit          int    `json:"limit"`
	Active         int    `json:"active"`
	Waiting        int    `json:"waiting"`
	Queued         uint64 `json:"queued"`
	QueueFull      uint64 `json:"queue_full"`
	QueueTimeout   uint64 `json:"queue_timeout"`
	Rejected       uint64 `json:"rejected"`
	Overloads      uint64 `json:"overloads"`
}

type lane struct {
	dynamic  *readController
	capacity int
	shedding bool
	mu       sync.Mutex
	LimitStats
	max                 int
	queue               list.List
	nextSample          time.Time
	busy, slow, samples int
}

// NewLimits sets the initial and maximum in-flight requests per lane.
// A nonpositive maximum disables that lane's limiter.
func NewLimits(read, write int) *Limits {
	makeLane := func(n int) *lane {
		if n <= 0 {
			return nil
		}
		return &lane{LimitStats: LimitStats{Limit: n}, max: n}
	}
	return &Limits{read: makeLane(read), write: makeLane(write)}
}

func (l *Limits) Stats() map[string]LimitStats {
	if l == nil {
		return nil
	}
	out := make(map[string]LimitStats, 2)
	for name, g := range map[string]*lane{"read": l.read, "write": l.write} {
		if g != nil {
			g.mu.Lock()
			out[name] = g.LimitStats
			g.mu.Unlock()
		}
	}
	return out
}

func (l *Limits) Wrap(next http.RoundTripper) http.RoundTripper {
	if l == nil || (l.read == nil && l.write == nil) {
		return next
	}
	return &limitedTransport{l, next}
}

type limitedTransport struct {
	*Limits
	next http.RoundTripper
}

// Caller holds the lock. Grant permits directly to the oldest waiters so
// new traffic cannot bypass the queue or wake all waiting goroutines.
func (g *lane) dispatch() {
	for g.Active < g.Limit && g.Waiting > 0 {
		ch := g.queue.Remove(g.queue.Front()).(chan struct{})
		g.Waiting--
		g.Active++
		close(ch)
	}
}

func (g *lane) acquire(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	g.mu.Lock()
	if g.Active < g.Limit {
		g.Active++
		g.mu.Unlock()
		return true
	}
	depth := max(maxWaiting, g.capacity)
	if g.shedding {
		depth = min(depth, 2*g.Limit)
	}
	if g.Waiting >= depth {
		g.QueueFull++
		g.Rejected++
		g.mu.Unlock()
		return false
	}
	ch := make(chan struct{})
	elem := g.queue.PushBack(ch)
	g.Waiting++
	g.Queued++
	g.mu.Unlock()

	timer := time.NewTimer(maxQueueTime)
	defer timer.Stop()
	select {
	case <-ch:
		if ctx.Err() == nil {
			return true
		}
	case <-ctx.Done():
	case <-timer.C:
	}
	g.mu.Lock()
	// A grant can race with cancellation or the queue deadline.
	select {
	case <-ch:
		g.Active--
		g.dispatch()
	default:
		g.queue.Remove(elem)
		g.Waiting--
	}
	if ctx.Err() == nil {
		g.QueueTimeout++
		g.Rejected++
	}
	g.mu.Unlock()
	return false
}

func (g *lane) release(elapsed time.Duration, overloaded bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Active--
	g.Completed++
	g.UpstreamMicros += uint64(elapsed.Microseconds())
	g.adjust(time.Now(), elapsed, overloaded)
	g.dispatch()
}

// Use time to response headers, excluding local admission delay. At most
// once per window, back off on overload or sustained slow responses. Grow
// by one on healthy windows, retaining enough capacity to probe recovery.
func (g *lane) adjust(now time.Time, elapsed time.Duration, overloaded bool) {
	if g.dynamic != nil {
		g.dynamic.adjust(g, now, elapsed, overloaded)
		return
	}
	g.samples++
	if overloaded {
		g.busy++
		g.Overloads++
	}
	if elapsed >= 75*time.Millisecond {
		g.slow++
	}
	if g.nextSample.IsZero() {
		g.nextSample = now.Add(sampleWindow)
	}
	if now.Before(g.nextSample) {
		return
	}
	switch {
	case g.busy > 0 || (g.samples >= 8 && g.slow*4 >= g.samples):
		g.Limit = max(1, g.max/3, g.Limit-(g.Limit+3)/4)
	case g.Limit < g.max && g.slow*10 < g.samples:
		g.Limit++
	}
	g.busy, g.slow, g.samples = 0, 0, 0
	g.nextSample = now.Add(sampleWindow)
}

func (t *limitedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	g := t.write
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		g = t.read
	}
	if g == nil {
		return t.next.RoundTrip(r)
	}
	arrival := time.Now()
	if !g.acquire(r.Context()) {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable",
			Header: http.Header{"Retry-After": {"1"}, "Cache-Control": {"no-store"}},
			Body:   http.NoBody, Request: r,
		}, nil
	}
	start := time.Now()
	g.mu.Lock()
	g.Admitted++
	g.WaitMicros += uint64(start.Sub(arrival).Microseconds())
	g.mu.Unlock()
	res, err := t.next.RoundTrip(r)
	elapsed := time.Since(start)
	if err != nil {
		g.release(elapsed, r.Context().Err() == nil)
		return res, err
	}
	overloaded := res.StatusCode == 429 || res.StatusCode == 502 || res.StatusCode == 503 || res.StatusCode == 504
	if res.Body == nil || res.Body == http.NoBody || res.StatusCode == 101 {
		g.release(elapsed, overloaded)
	} else {
		res.Body = &limitedBody{ReadCloser: res.Body, lane: g, elapsed: elapsed, overloaded: overloaded}
	}
	return res, nil
}

type limitedBody struct {
	io.ReadCloser
	lane       *lane
	elapsed    time.Duration
	overloaded bool
	once       sync.Once
}

func (b *limitedBody) done() {
	b.once.Do(func() { b.lane.release(b.elapsed, b.overloaded) })
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.done()
	}
	return n, err
}

func (b *limitedBody) Close() error {
	defer b.done()
	return b.ReadCloser.Close()
}
