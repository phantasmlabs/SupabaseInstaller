package hareadcache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// EnableP6 must be called once before starting watchers or serving requests.
// A distinct namespace keeps the lease protocol separate from older seats.
func (c *Proxy) EnableP6() {
	if c.p6 {
		return
	}
	c.p6 = true
	c.namespace += "p6:"
	c.memo = new(subjectMemo)
	// A memo belongs to one fixed verification policy for its entire lifetime.
	c.policy.Secret = append([]byte(nil), c.policy.Secret...)
}

type subjectEntry struct {
	fingerprint [sha256.Size]byte
	second      int64
	subject     string
}

type subjectMemo [8192]atomic.Pointer[subjectEntry]

// All temporal claims accepted by Policy.subject use whole Unix seconds.
// Reuse only a positive verification of exactly the same bearer and second.
// Never retain a bearer, cache a failure, or skip request-shape validation.
func (c *Proxy) subject(auth string, now int64) string {
	if c.memo == nil || len(auth) > 8192+len("Bearer ") {
		return c.policy.subject(auth, now)
	}
	digest := sha256.Sum256([]byte(auth))
	slot := &c.memo[binary.LittleEndian.Uint16(digest[:])%uint16(len(c.memo))]
	if e := slot.Load(); e != nil && e.second == now && e.fingerprint == digest {
		return e.subject
	}
	sub := c.policy.subject(auth, now)
	if sub != "" && len(sub) <= 128 {
		slot.Store(&subjectEntry{digest, now, sub})
	}
	return sub
}

// One Redis key holds either a short, random lease or an authenticated page.
// A peer may replace a stale page only if it has not changed since validation.
// Lost leases, eviction and retries cannot overwrite a newer generation.
const takePage = `
local entry = redis.call("GET", KEYS[1])
if entry and entry ~= ARGV[2] then return entry end
redis.call("SET", KEYS[1], ARGV[1], "PX", 125)
return false`

const putPage = `
if redis.call("GET", KEYS[1]) ~= ARGV[1] then return 0 end
redis.call("SET", KEYS[1], ARGV[2], "PX", ARGV[3])
return 1`

func (c *Proxy) claim(ctx context.Context, key string) (*page, string) {
	if c.db == nil || time.Now().UnixNano() < c.retryAt.Load() {
		return nil, ""
	}
	var token [16]byte
	rand.Read(token[:])
	lease := string(token[:])
	var stale string
	waited := false
	deadline := time.Now().Add(12 * time.Millisecond)
	for delay := time.Millisecond; ; {
		raw, err := c.db.Eval(ctx, takePage, []string{key}, lease, stale).Text()
		if err == redis.Nil {
			return nil, lease
		}
		if err != nil {
			if ctx.Err() == nil {
				c.offline()
			}
			return nil, ""
		}
		if len(raw) != len(token) {
			if p := c.decode(key, []byte(raw)); p != nil {
				if waited {
					c.peerMerged.Add(1)
				}
				return p, ""
			}
			if stale != "" || len(raw) > 2*maxPage {
				return nil, ""
			}
			stale = raw
			continue
		}
		if time.Now().Add(delay).After(deadline) {
			c.peerTimeout.Add(1)
			return nil, ""
		}
		waited = true
		select {
		case <-ctx.Done():
			return nil, ""
		case <-time.After(delay):
		}
		delay *= 2
	}
}

func (c *Proxy) publish(ctx context.Context, job put, wire []byte, ttl time.Duration) {
	// The watcher may have invalidated this page while the store queue drained.
	c.mu.Lock()
	valid := c.validLocked(job.p)
	c.mu.Unlock()
	if valid && c.db.Eval(ctx, putPage, []string{job.key}, job.lease, wire, ttl.Milliseconds()).Err() != nil && ctx.Err() == nil {
		c.offline()
	}
}
