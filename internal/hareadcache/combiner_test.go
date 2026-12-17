package hareadcache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const combinedID = "00000000-1234-1234-1234-00000000000a"
const combinedBody = `{"sku":42,"oid":"` + combinedID + `"}`

func combinedSeat(t *testing.T, seat, shard int) *Proxy {
	t.Helper()
	c := &Proxy{P0: true, ready: true, policy: testPolicyFixture(), orders: newOrderCache()}
	c.orders.slots[orderAlice] = &orderSlot{}
	c.batch = &Batch{ctx: t.Context(), owner: c, p6: true, protected: true, sharded: true, input: make(chan purchase, 10), jobs: make(chan []purchase), size: 32, workerConfig: &pgx.ConnConfig{}}
	if seat == shard {
		// Capture jobs ourselves rather than starting a real SQL connection.
		c.batch.combiner = &writeCombiner{shard: shard}
	} else if err := c.EnableWriteCombining(seat, shard); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCombinedWriteSingleOwner(t *testing.T) {
	owner := combinedSeat(t, 0, 0)
	follower := combinedSeat(t, 2, 0)
	follower.batch.combiner.transport = limitOrigin(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "http://cache0:8081/rest/v1/rpc/sbi_buy" || req.GetBody != nil || req.Header.Get(combinedHop) != "1" {
			t.Error("unsafe peer request")
		}
		w := httptest.NewRecorder()
		CommerceShards{owner, nil}.ServeHTTP(w, req)
		return w.Result(), nil
	})
	done := make(chan *httptest.ResponseRecorder, 2)
	for _, seat := range []*Proxy{owner, follower} {
		go func() {
			w := httptest.NewRecorder()
			CommerceShards{seat, nil}.ServeHTTP(w, batchRequest(combinedBody))
			done <- w
		}()
	}
	// Accumulate buys from two seats before starting the assembler.
	deadline := time.Now().Add(time.Second)
	for len(owner.batch.input) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("not combined")
		}
		time.Sleep(time.Millisecond)
	}
	go owner.batch.assemble()
	group := <-owner.batch.jobs
	if len(group) != 2 || group[0].customer != orderAlice || group[1].customer != orderAlice {
		t.Fatal("mixed identities")
	}
	owner.batch.execute(group, func(context.Context, []string, []int32, []string) ([]string, error) {
		if len(done) != 0 {
			t.Error("receipt before commit")
		}
		return []string{"ok", "ok"}, nil
	})
	for range 2 {
		w := <-done
		if w.Code != 200 || w.Body.String() != `"`+combinedID+`"` {
			t.Error(w.Code, w.Body)
		}
	}
	if owner.batch.Stats()["calls"] != 1 || owner.batch.Stats()["received"] != 1 || follower.batch.Stats()["forwarded"] != 1 || follower.batch.Stats()["calls"] != 0 || owner.orders.slots[orderAlice] != nil || follower.orders.slots[orderAlice] != nil {
		t.Fatal("bad accounting or invalidation")
	}
}

func TestCombinedWriteLostReceipt(t *testing.T) {
	for _, response := range []string{"", `"another-id"`, "redirect"} {
		c := combinedSeat(t, 1, 0)
		calls := 0
		c.batch.combiner.transport = limitOrigin(func(req *http.Request) (*http.Response, error) {
			calls++
			if response == "" {
				return nil, errors.New("connection lost")
			}
			status := 200
			if response == "redirect" {
				status = 307
			}
			return &http.Response{StatusCode: status, ContentLength: int64(len(response)), Body: io.NopCloser(strings.NewReader(response))}, nil
		})
		w := httptest.NewRecorder()
		CommerceShards{c, nil}.ServeHTTP(w, batchRequest(combinedBody))
		if calls != 1 || len(c.batch.input) != 0 || w.Code != 502 || c.batch.Stats()["forward_unknown"] != 1 || c.orders.slots[orderAlice] != nil {
			t.Fatal("unexpected success, retry or stale cache")
		}
	}
}

func TestCombinedWriteFailClosed(t *testing.T) {
	c := combinedSeat(t, 1, 0)
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Set(combinedHop, "1") },
		func(r *http.Request) { r.Header.Del("Authorization") },
		func(r *http.Request) { r.Header.Set("Cookie", "sid=x") },
	} {
		req := batchRequest(combinedBody)
		change(req)
		w := httptest.NewRecorder()
		CommerceShards{c, nil}.ServeHTTP(w, req)
		if w.Code != 503 || c.batch.Stats()["forwarded"] != 0 || len(c.batch.input) != 0 {
			t.Fatal("unexpected forwarding")
		}
	}
	c.batch.combiner.pending = make(chan struct{})
	w := httptest.NewRecorder()
	CommerceShards{c, nil}.ServeHTTP(w, batchRequest(combinedBody))
	if w.Code != 503 || c.batch.rejected.Load() != 1 || c.batch.Stats()["forwarded"] != 0 {
		t.Fatal("queue not bounded")
	}
	if c.EnableWriteCombining(1, 0) == nil {
		t.Fatal("double configuration")
	}
	c.batch.combiner = nil
	if c.EnableWriteCombining(3, 0) == nil || c.EnableWriteCombining(1, 2) == nil {
		t.Fatal("invalid owner")
	}
	if err := c.EnableWriteCombining(1, 1); err != nil {
		t.Fatal(err)
	}
	if c.batch.combiner.endpoint != "" {
		t.Fatal("wrong assembler seat")
	}
}
