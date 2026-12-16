package hareadcache

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type commerceBatch string

func (r commerceBatch) Scan(dst ...any) error {
	*dst[0].(*string) = string(r)
	return nil
}

type commerceWriter struct {
	t         *testing.T
	listening bool
	eligible  bool
	cursors   []int64
	batches   []string
	signal    bool
}

func (w *commerceWriter) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if sql != "LISTEN sbi_cache_ddl" || len(args) != 0 {
		w.t.Fatal(sql, args)
	}
	w.listening = true
	return pgconn.CommandTag{}, nil
}

func (w *commerceWriter) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if !w.listening {
		w.t.Fatal("must subscribe to DDL before eligibility")
	}
	if sql == "SELECT sbi_readcache.commerce_eligible()" && len(args) == 0 {
		return watchRow(w.eligible)
	}
	if sql != "SELECT sbi_readcache.collect($1)" || len(args) != 1 || len(w.batches) == 0 {
		w.t.Fatal(sql, args)
	}
	w.cursors = append(w.cursors, args[0].(int64))
	out := w.batches[0]
	w.batches = w.batches[1:]
	return commerceBatch(out)
}

func (w *commerceWriter) WaitForNotification(ctx context.Context) (*pgconn.Notification, error) {
	if w.signal {
		return &pgconn.Notification{Channel: watchDDL, Payload: "56:1"}, nil
	}
	if len(w.batches) == 0 {
		return nil, errors.New("connection lost")
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestWatchCommerceSession(t *testing.T) {
	const id = "0dc16b0e-4ca5-4a0e-9c84-57b2f3cf56f1"
	for _, tc := range []struct {
		name           string
		refuse, signal bool
		batches        []string
		want           []string
		cursors        []int64
	}{
		{"no order trigger", true, false, nil, nil, nil},
		{"ready before changes", false, false, []string{"10|", "10|", "12|42:50," + id + ";42:49"}, []string{"true", "42=50", "orders " + id, "42=49", "false"}, []int64{-1, 10, 10}},
		{"ignore untrusted data", false, true, []string{"10|", "11|56:1"}, []string{"true", "false"}, []int64{-1}},
		{"overrun closes session", false, false, []string{"20|", ""}, []string{"true", "false"}, []int64{-1, 20}},
		{"reset dominates", false, false, []string{"20|", "22|1:3,p,2:4,o;2:5"}, []string{"true", "products ", "orders ", "2=5", "false"}, []int64{-1, 20}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := &commerceWriter{t: t, eligible: !tc.refuse, batches: tc.batches, signal: tc.signal}
			var got []string
			e := commerceEvents{
				func(id string) { got = append(got, "products "+id) },
				func(id string) { got = append(got, "orders "+id) },
				func(id string, value int64) { got = append(got, fmt.Sprintf("%s=%d", id, value)) },
			}
			e.session(t.Context(), writer, func(b bool) { got = append(got, fmt.Sprint(b)) }, time.Millisecond)
			if !reflect.DeepEqual(got, tc.want) || !reflect.DeepEqual(writer.cursors, tc.cursors) {
				t.Fatal(got, writer.cursors)
			}
		})
	}
}

func TestWatchCommerceRejectsInvalidBatch(t *testing.T) {
	e := commerceEvents{func(string) {}, func(string) {}, func(string, int64) {}}
	for _, wire := range []string{"", "1", "0|", "2|", "3|p", "2|!", "2|1:0;2:0", "2|0:0", "2|1:-1", "2|1:01", "2|3:2147483648", "2|2:5,", "2|not-a-user", "2|" + strings.Repeat("p,", 2048) + "o", "130|" + strings.Repeat("p;", 128) + "o"} {
		if _, ok := e.consume(1, wire); ok {
			t.Fatalf("accepted invalid payload %.60s", wire)
		}
	}
	var got []bool
	WatchCommerce(t.Context(), "host=localhost", "products", func(b bool) { got = append(got, b) }, e.product, e.order, e.stock)
	if !reflect.DeepEqual(got, []bool{false}) {
		t.Fatal(got)
	}
}
