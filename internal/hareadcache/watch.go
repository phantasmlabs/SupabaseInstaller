package hareadcache

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	watchDDL   = "sbi_cache_ddl"
	watchPulse = 20 * time.Millisecond
)

var watchTable = regexp.MustCompile("^[a-z_][a-z0-9_]{0,62}$")

// Watch consumes committed changes on a dedicated writer connection. The
// caller must discard all entries and fence outstanding fills on ready(false).
// Invalidate("") evicts a relation; positive decimal IDs evict matching rows.
// Callbacks are serialized and must not block on network I/O.
func Watch(ctx context.Context, dsn, relation string, ready func(bool), invalidate func(string)) {
	ready(false)
	if dsn == "" || !watchTable.MatchString(relation) {
		return
	}
	// Match the SQL channel name. MD5 here is a compact identifier, not a
	// credential. Notifications can only force eviction, never supply data.
	hash := md5.Sum([]byte(relation))
	channel := "sbi_cache_" + hex.EncodeToString(hash[:])
	watchWriter(ctx, dsn, func(conn watchConn) {
		watchSession(ctx, conn, channel, relation, ready, invalidate, watchPulse)
	})
}

func watchWriter(ctx context.Context, dsn string, session func(watchConn)) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return
	}
	cfg.RuntimeParams["search_path"] = "pg_catalog"
	// A reachable former writer may now be a standby. Ask pgx to try the
	// next host rather than reopening the same read-only connection forever.
	cfg.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsReadWrite
	if cfg.ConnectTimeout == 0 || cfg.ConnectTimeout > 2*time.Second {
		cfg.ConnectTimeout = 2 * time.Second
	}
	for ctx.Err() == nil {
		connect, cancel := context.WithTimeout(ctx, 8*time.Second)
		conn, err := pgx.ConnectConfig(connect, cfg)
		cancel()
		if err == nil {
			session(conn)
			closeCtx, stop := context.WithTimeout(context.Background(), time.Second)
			_ = conn.Close(closeCtx)
			stop()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

type watchConn interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	WaitForNotification(context.Context) (*pgconn.Notification, error)
}

func watchSession(ctx context.Context, conn watchConn, channel, relation string, ready func(bool), invalidate func(string), pulse time.Duration) {
	// Install both subscriptions before validating. A change during the
	// validation query is queued on the same session and consumed below.
	start, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, err := conn.Exec(start, "LISTEN "+watchDDL+"; LISTEN "+channel)
	cancel()
	if err != nil {
		return
	}
	first := true
	var nextCheck time.Time
	for ctx.Err() == nil {
		check, stop := context.WithTimeout(ctx, 500*time.Millisecond)
		var eligible bool
		if time.Now().After(nextCheck) {
			err = conn.QueryRow(check, "SELECT sbi_readcache.eligible($1)", relation).Scan(&eligible)
			if err != nil || !eligible {
				stop()
				return
			}
			nextCheck = time.Now().Add(time.Second)
		}
		err = conn.QueryRow(check, "SELECT sbi_readcache.flush($1)", relation).Scan(&eligible)
		stop()
		if err != nil || !eligible || ctx.Err() != nil {
			return
		}
		if first {
			first = false
			defer ready(false)
			ready(true)
		}
		// Use a fixed deadline for each batch so busy channels never starve
		// writer, ACL, trigger and liveness checks.
		batch, end := context.WithTimeout(ctx, pulse)
		for batch.Err() == nil {
			n, err := conn.WaitForNotification(batch)
			if n != nil {
				if n.Channel != channel {
					end()
					return // DDL: discard entries and revalidate before serving
				}
				evictBatch(n.Payload, invalidate)
			}
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) && batch.Err() != nil {
					break
				}
				end()
				return
			}
		}
		end()
	}
}

func evictBatch(payload string, invalidate func(string)) {
	if payload == "" || len(payload) > 5120 || strings.Count(payload, ",") >= 256 {
		invalidate("")
		return
	}
	for item := range strings.SplitSeq(payload, ",") {
		id, err := strconv.ParseInt(item, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != item {
			invalidate("")
			return
		}
		invalidate(item)
	}
}
