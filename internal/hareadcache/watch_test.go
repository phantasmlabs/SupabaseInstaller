package hareadcache

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type watchRow bool

func (r watchRow) Scan(dst ...any) error {
	*dst[0].(*bool) = bool(r)
	return nil
}

type fakeWatch struct {
	t             *testing.T
	listening     bool
	checks        int
	checksAllowed int
	refuse        bool
	queue         []string
}

func (c *fakeWatch) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if sql != "LISTEN sbi_cache_ddl; LISTEN fixture" || len(args) != 0 {
		c.t.Fatal(sql, args)
	}
	c.listening = true
	return pgconn.CommandTag{}, nil
}

func (c *fakeWatch) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if !c.listening || (sql != "SELECT sbi_readcache.eligible($1)" && sql != "SELECT sbi_readcache.flush($1)") || len(args) != 1 || args[0] != "products" {
		c.t.Fatal(sql, args)
	}
	if sql == "SELECT sbi_readcache.eligible($1)" {
		return watchRow(!c.refuse)
	}
	if sql == "SELECT sbi_readcache.flush($1)" {
		c.checks++
	}
	return watchRow(c.checks <= c.checksAllowed)
}

func (c *fakeWatch) WaitForNotification(ctx context.Context) (*pgconn.Notification, error) {
	if len(c.queue) == 0 {
		return nil, errors.New("lost writer")
	}
	event := c.queue[0]
	c.queue = c.queue[1:]
	switch event {
	case "timeout":
		<-ctx.Done()
		return nil, ctx.Err()
	case "ddl":
		return &pgconn.Notification{Channel: watchDDL}, nil
	default:
		return &pgconn.Notification{Channel: "fixture", Payload: event}, nil
	}
}

func TestWatchAdmissionAndEviction(t *testing.T) {
	for _, tc := range []struct {
		name        string
		checks      int
		input, want []string
	}{
		{"missing triggers", 0, []string{"1"}, nil},
		{"backlogged queue", 0, []string{"1"}, nil},
		{"only decimal ids are narrow", 1, []string{"7", "9223372036854775807", "0", "-1", "01", "+10", "9223372036854775808", "other", ""},
			[]string{"on", "7", "9223372036854775807", "", "", "", "", "", "", "", "off"}},
		{"invalid after heartbeat", 1, []string{"timeout", "2"}, []string{"on", "off"}},
		{"no second ready", 3, []string{"timeout", "timeout", "3"}, []string{"on", "3", "off"}},
		{"DDL closes session", 1, []string{"1", "ddl", "2"}, []string{"on", "1", "off"}},
		{"ordered batch", 1, []string{"3,2,6"}, []string{"on", "3", "2", "6", "off"}},
		{"lost writer", 1, nil, []string{"on", "off"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			conn := &fakeWatch{t: t, checksAllowed: tc.checks, refuse: tc.name == "missing triggers", queue: tc.input}
			watchSession(t.Context(), conn, "fixture", "products", func(on bool) {
				if on {
					got = append(got, "on")
				} else {
					got = append(got, "off")
				}
			}, func(id string) { got = append(got, id) }, 5*time.Millisecond)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatal(got)
			}
		})
	}
}

func TestWatchRejectsInvalidConfiguration(t *testing.T) {
	for _, name := range []string{"", "public.orders", "orders; LISTEN secret", "$", "one\n"} {
		var got []bool
		Watch(t.Context(), "host=localhost", name, func(b bool) { got = append(got, b) }, func(string) { t.Fatal("unexpected event") })
		if !reflect.DeepEqual(got, []bool{false}) {
			t.Fatal(name, got)
		}
	}
}

func TestWatchBoundedBatch(t *testing.T) {
	for _, n := range []int{1, 255, 256, 257, 1000} {
		const maxID = "9223372036854775807"
		var calls []string
		evictBatch(strings.TrimSuffix(strings.Repeat(maxID+",", n), ","), func(id string) { calls = append(calls, id) })
		if n > 256 {
			if !reflect.DeepEqual(calls, []string{""}) {
				t.Fatal("oversized batch did not evict the relation")
			}
		} else if len(calls) != n || calls[0] != maxID {
			t.Fatal(n, calls)
		}
	}
}
