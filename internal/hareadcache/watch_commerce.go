package hareadcache

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var customerUUID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

// WatchCommerce reads protected batches from the authorized writer. Anyone
// with a database connection could send a NOTIFY, so a notification may
// only disable the cache, never set stock or transmit customer identifiers.
func WatchCommerce(ctx context.Context, dsn, relation string, ready func(bool), invalidate, invalidateOrder func(string), stock func(string, int64)) {
	ready(false)
	if dsn == "" || relation != "sbi_products" {
		return
	}
	events := commerceEvents{invalidate, invalidateOrder, stock}
	watchWriter(ctx, dsn, func(conn watchConn) {
		events.session(ctx, conn, ready, watchPulse)
	})
}

type commerceEvents struct {
	product, order func(string)
	stock          func(string, int64)
}

func (e commerceEvents) session(ctx context.Context, conn watchConn, ready func(bool), pulse time.Duration) {
	start, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, err := conn.Exec(start, "LISTEN "+watchDDL)
	cancel()
	if err != nil {
		return
	}
	var nextCheck time.Time
	cursor := int64(-1)
	for ctx.Err() == nil {
		check, stop := context.WithTimeout(ctx, 500*time.Millisecond)
		if time.Now().After(nextCheck) {
			var eligible bool
			err = conn.QueryRow(check, "SELECT sbi_readcache.commerce_eligible()").Scan(&eligible)
			if err != nil || !eligible {
				stop()
				return
			}
			nextCheck = time.Now().Add(time.Second)
		}
		var batch string
		err = conn.QueryRow(check, "SELECT sbi_readcache.collect($1)", cursor).Scan(&batch)
		stop()
		if err != nil || ctx.Err() != nil {
			return
		}
		next, ok := e.consume(cursor, batch)
		if !ok {
			return
		}
		if cursor < 0 {
			defer ready(false)
			ready(true)
		}
		cursor = next
		wait, end := context.WithTimeout(ctx, pulse)
		n, err := conn.WaitForNotification(wait)
		timedOut := wait.Err() != nil && errors.Is(err, context.DeadlineExceeded)
		end()
		if n != nil || !timedOut {
			return
		}
	}
}

// The cursor advances exactly once per committed batch. A lost ring slot,
// stale backlog, malformed change or writer transition fails closed.
func (e commerceEvents) consume(prev int64, wire string) (int64, bool) {
	head, tail, ok := strings.Cut(wire, "|")
	next, err := strconv.ParseInt(head, 10, 64)
	if !ok || err != nil || next < 0 || next < prev || len(tail) > 1<<20 {
		return 0, false
	}
	if tail == "" {
		return next, prev < 0 || prev == next
	}
	if prev < 0 || next-prev > 128 || next-prev != int64(1+strings.Count(tail, ";")) {
		return 0, false
	}
	for batch := range strings.SplitSeq(tail, ";") {
		if strings.Count(batch, ",") >= 2048 {
			return 0, false
		}
		// A shape, static-field or membership change supersedes every
		// stock marker in this batch, independent of SQL row order.
		reset := strings.Contains(batch, "p")
		for item := range strings.SplitSeq(batch, ",") {
			switch item {
			case "o":
				e.order("")
			case "p":
				e.product("")
			default:
				id, raw, stock := strings.Cut(item, ":")
				if !stock {
					if !customerUUID.MatchString(item) {
						return 0, false
					}
					e.order(item)
					continue
				}
				n, err := strconv.ParseInt(id, 10, 32)
				if err != nil || n < 1 || strconv.FormatInt(n, 10) != id {
					return 0, false
				}
				value, err := strconv.ParseInt(raw, 10, 32)
				if err != nil || value < 0 || strconv.FormatInt(value, 10) != raw {
					return 0, false
				}
				if !reset {
					e.stock(id, value)
				}
			}
		}
	}
	return next, true
}
