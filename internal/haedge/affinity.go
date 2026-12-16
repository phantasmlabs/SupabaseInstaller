package haedge

import (
	"bytes"
	"crypto/sha256"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// EnableAffinity opts into commerce read placement at initialization.
// Admission and authentication remain mandatory after hashing.
func (e *Edge) EnableAffinity() error {
	if !e.commerce {
		return invalid
	}
	e.affinity = true
	return nil
}

// Rendezvous hashing ranks each seat independently. Losing a seat only
// moves its own keys. A queued request keeps the ranking, never a permit.
// No credential (or digest) is stored in that ranking.
func rankSeats(seats, key string) string {
	var scores [3][sha256.Size]byte
	var order [3]byte
	for i := 0; i < len(seats); i++ {
		digest := sha256.Sum256([]byte(key + ":" + seats[i:i+1]))
		j := i
		for j > 0 && bytes.Compare(digest[:], scores[j-1][:]) > 0 {
			scores[j], order[j] = scores[j-1], order[j-1]
			j--
		}
		scores[j], order[j] = digest, seats[i]
	}
	return string(order[:len(seats)])
}

// AffinitySeat returns the first choice for an all-healthy layout. Actual
// routing checks capacity, health, and drain state under the admission lock.
func AffinitySeat(seats, key string) string {
	if !layout.MatchString(seats) || key == "" {
		return ""
	}
	return rankSeats(seats, key)[:1]
}

func (e *Edge) readRanking(r *http.Request) string {
	if !e.affinity || r.Method != http.MethodGet || !e.mayCache(r) {
		return ""
	}
	if r.URL.Path == "/rest/v1/sbi_orders" {
		// Hash the same session identity used by the private cache. This is a
		// placement hint only. Never decode unverified claims to grant access.
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if len(token) == 0 || len(token) > 8192 {
			return ""
		}
		return rankSeats(e.seats, "orders:"+token)
	}
	if len(r.URL.RawQuery) > 160 {
		return ""
	}
	var category string
	for arg := range strings.SplitSeq(r.URL.RawQuery, "&") {
		k, v, _ := strings.Cut(arg, "=")
		if k != "category" {
			continue
		}
		raw, ok := strings.CutPrefix(v, "eq.")
		n, err := strconv.ParseUint(raw, 10, 31)
		if !ok || err != nil || category != "" || strconv.FormatUint(n, 10) != raw {
			return ""
		}
		category = raw
	}
	if category == "" {
		return ""
	}
	return rankSeats(e.seats, "category:"+category)
}

// EnableBalancedAffinity allows a busy preferred seat to spill a read to the
// least loaded healthy seat. Counts are local to this Edge, not global load.
func (e *Edge) EnableBalancedAffinity() error {
	if err := e.EnableAffinity(); err != nil {
		return err
	}
	e.spill = true
	return nil
}

// Called under the admission lock. Keep locality for small bursts. Recheck
// health and hard capacity at admission even after choosing a preference.
func (e *Edge) balanceRanking(now time.Time, rank string) string {
	if !e.spill || len(rank) < 2 {
		return rank
	}
	home := rank[:1]
	low := ""
	for i := range len(e.seats) {
		seat := e.seats[i : i+1]
		if seat == e.held || e.seatFull(seat) || !e.healthy(seat, now) {
			continue
		}
		if low == "" || e.active[seat] < e.active[low] {
			low = seat
		}
	}
	if low == "" || e.active[home] <= 2*e.active[low]+32 {
		return rank
	}
	return low + strings.Replace(rank, low, "", 1)
}
