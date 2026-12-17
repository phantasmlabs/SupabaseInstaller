package hareadcache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

// The P6 lab is a private three-seat network. Peer targets are never taken
// from an inbound URL, Host, or forwarding header.
const combinedHop = "X-Sbi-Combined"

type writeCombiner struct {
	shard                        int
	endpoint                     string // Empty on this shard's designated assembler.
	transport                    http.RoundTripper
	pending                      chan struct{}
	forwarded, unknown, received atomic.Uint64
}

// EnableWriteCombining runs once after EnableBatchWriter and before serving.
// A forwarded purchase must pass the owner's normal JWT, shape and shard
// checks. The hop marker is only a loop guard; it grants no authority.
func (c *Proxy) EnableWriteCombining(seat, shard int) error {
	b := c.batch
	if !c.P0 || seat < 0 || seat >= 3 || shard < 0 || shard >= 2 || b == nil || !b.p6 || !b.protected || !b.sharded || b.combiner != nil || b.owner != c || b.workerConfig == nil {
		return errors.New("invalid P0 write combiner")
	}
	peer := &writeCombiner{shard: shard}
	if seat == shard {
		// Three seats normally each use one connection per shard. Keep only
		// two active at the assembler, overlapping one commit with the next.
		go b.worker(b.workerConfig.Copy())
	} else {
		peer.endpoint = "http://cache" + strconv.Itoa(shard) + ":8081/rest/v1/rpc/sbi_buy"
		tr := &http.Transport{MaxConnsPerHost: 128, MaxIdleConns: 128, MaxIdleConnsPerHost: 128, IdleConnTimeout: 45 * time.Second, DisableCompression: true}
		context.AfterFunc(b.ctx, tr.CloseIdleConnections)
		peer.transport = tr
		peer.pending = make(chan struct{}, 512)
	}
	b.combiner = peer
	return nil
}

// Never follow redirects, retry a lost response or submit locally on failure.
// Acknowledgement must name exactly the order that was submitted.
func (c *Proxy) forwardPurchase(r *http.Request, sub, oid string, body []byte) (status string) {
	peer := c.batch.combiner
	select {
	case peer.pending <- struct{}{}:
		defer func() { <-peer.pending }()
	default:
		c.batch.rejected.Add(1)
		return "busy"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer.endpoint, bytes.NewReader(body))
	if err != nil {
		return "busy"
	}
	req.GetBody = nil
	req.Header.Set("Authorization", r.Header.Get("Authorization"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(combinedHop, "1")
	peer.forwarded.Add(1)
	defer func() {
		if status == "unknown" {
			peer.unknown.Add(1)
		}
		if status == "unknown" || status == "ok" {
			c.InvalidateOrder(sub)
		}
	}()
	res, err := peer.transport.RoundTrip(req)
	if err != nil {
		return "unknown"
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 513))
	if err != nil || len(b) > 512 || (res.ContentLength >= 0 && int64(len(b)) != res.ContentLength) {
		return "unknown"
	}
	switch res.StatusCode {
	case http.StatusOK:
		if len(b) == len(oid)+2 && b[0] == '"' && b[len(b)-1] == '"' && string(b[1:len(b)-1]) == oid {
			return "ok"
		}
	case http.StatusConflict:
		if bytes.Equal(b, []byte(conflictBody)) {
			return "conflict"
		}
	case http.StatusInternalServerError:
		if bytes.Equal(b, []byte(unavailableBody)) {
			return "unavailable"
		}
	case http.StatusServiceUnavailable:
		if bytes.Equal(b, []byte(busyBody)) || string(b) == "shard unavailable\n" {
			return "busy"
		}
	}
	return "unknown"
}
