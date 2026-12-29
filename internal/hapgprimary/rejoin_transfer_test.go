package hapgprimary

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func testTransferOffer() RejoinOffer {
	p := gateTerm()
	p.Scope = "sbi-ha-" + strings.Repeat("1", 32)
	c := p
	c.Seat = "B"
	c.Timeline++
	c.Revision += 2
	c.Lease++
	h := HandoffEvidence{Previous: p, Current: c, OldWriterIsolated: true, Synchronous: true, FlushLSN: 90, ReplayLSN: 100, ReplayTimeline: p.Timeline}
	return RejoinOffer{Proof: h, DeletedAt: p.Revision + 1, Replay: 120, Manifest: strings.Repeat("2", 64), Standby: CleanStandby{Volume: p.Scope + "-rejoin-a-" + strings.Repeat("3", 32) + "-data", Binding: strings.Repeat("4", 64), Seat: "A", Leader: c}}
}

func TestRejoinTransferEvidence(t *testing.T) {
	offer := testTransferOffer()
	tr := RejoinTransfer{Manifest: offer.Manifest, Strict: true}
	tr.TLS.Previous = offer.Proof.Previous
	if !tr.accepts(offer) {
		t.Fatal("valid evidence refused")
	}
	for i, edit := range []func(*RejoinOffer){
		func(o *RejoinOffer) { o.DeletedAt++ },
		func(o *RejoinOffer) { o.Proof.Previous.Lease++ },
		func(o *RejoinOffer) { o.Standby.Leader.Revision++ },
		func(o *RejoinOffer) { o.Standby.Volume += "/" },
		func(o *RejoinOffer) { o.Standby.Binding = "" },
		func(o *RejoinOffer) { o.Manifest = strings.Repeat("9", 64) },
		func(o *RejoinOffer) { o.Standby.Seat = "C" },
		func(o *RejoinOffer) { o.Replay = 99 },
		func(o *RejoinOffer) { o.Proof.Synchronous = false },
		func(o *RejoinOffer) { o.Proof.OldWriterIsolated = false },
	} {
		bad := offer
		edit(&bad)
		if tr.accepts(bad) {
			t.Fatal(i)
		}
	}
}

func TestRejoinTransferStream(t *testing.T) {
	o := testTransferOffer()
	l, s, c, other := remotePair(t, o.Proof.Previous)
	payload := bytes.Repeat([]byte("sample"), 1<<15)
	srv := RejoinTransfer{s, o.Manifest, int64(len(payload)), true}
	client := srv
	client.TLS = c
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	go func() {
		first := true
		done <- srv.serve(ctx, l, o, func(ctx context.Context, w io.Writer) error {
			if first {
				first = false
				entered <- struct{}{}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
				}
			}
			_, err := w.Write(payload)
			return err
		})
	}()
	consume := func(ctx context.Context, offer RejoinOffer, r io.Reader) error {
		if offer != o {
			return ErrRewindHandoff
		}
		b, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(b, payload) {
			return ErrRewindHandoff
		}
		return nil
	}
	result := make(chan error, 1)
	go func() { _, e := client.Pull(ctx, consume); result <- e }()
	select {
	case <-entered:
	case e := <-result:
		t.Fatalf("early exit %v", e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, e := client.Pull(ctx, consume); e == nil {
		t.Fatal("parallel transfer")
	}
	close(release)
	if e := <-result; e != nil {
		t.Fatal(e)
	}
	if _, e := client.Pull(ctx, func(context.Context, RejoinOffer, io.Reader) error { return nil }); e == nil {
		t.Fatal("partial import")
	}
	for i, edit := range []func(*RejoinTransfer){
		func(tr *RejoinTransfer) { tr.MaxBytes-- },
		func(tr *RejoinTransfer) { tr.Strict = false },
		func(tr *RejoinTransfer) { tr.Manifest = strings.Repeat("0", 64) },
		func(tr *RejoinTransfer) { tr.TLS.Previous.Lease++ },
		func(tr *RejoinTransfer) { tr.TLS.Identity = other },
		func(tr *RejoinTransfer) { tr.TLS.PeerSHA256[1]++ },
		func(tr *RejoinTransfer) { tr.TLS.ExpiresAt = time.Now() },
	} {
		tr := client
		edit(&tr)
		if _, e := tr.Pull(ctx, func(_ context.Context, _ RejoinOffer, r io.Reader) error {
			_, err := io.Copy(io.Discard, r)
			return err
		}); e == nil {
			t.Fatal(i)
		}
	}
	if got, e := client.Pull(ctx, consume); e != nil || got != o {
		t.Fatal(e)
	}
	cancel()
	if e := <-done; !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}

func TestRejoinTransferBadDigest(t *testing.T) {
	o := testTransferOffer()
	l, s, c, _ := remotePair(t, o.Proof.Previous)
	cfg, e := s.tlsConfig(true)
	if e != nil {
		t.Fatal(e)
	}
	srv := &http.Server{TLSConfig: cfg, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		raw, _ := json.Marshal(o)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set(offerHeader, base64.RawURLEncoding.EncodeToString(raw))
		w.Header().Set("Trailer", digestTrailer)
		_, _ = io.WriteString(w, "truncated")
		w.Header().Set(digestTrailer, strings.Repeat("a", 64))
	})}
	go srv.ServeTLS(l, "", "")
	defer srv.Close()
	client := RejoinTransfer{c, o.Manifest, 1024, true}
	var b bytes.Buffer
	got, e := client.Pull(t.Context(), func(_ context.Context, _ RejoinOffer, r io.Reader) error { _, e := io.Copy(&b, r); return e })
	if b.String() != "truncated" || e == nil || got != (RejoinOffer{}) {
		t.Fatal("bad digest", e, b.Len())
	}
}

func TestRejoinTransferChecksExportBeforeImportAndAfterStream(t *testing.T) {
	o := testTransferOffer()
	l, s, c, _ := remotePair(t, o.Proof.Previous)
	srv := RejoinTransfer{s, o.Manifest, 1024, true}
	client := RejoinTransfer{c, o.Manifest, 1024, true}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		attempt := 0
		done <- srv.serve(ctx, l, o, func(_ context.Context, w io.Writer) error {
			attempt++
			if attempt > 1 {
				_, _ = io.WriteString(w, "stale")
			}
			return ErrOldWriter
		})
	}()
	var b bytes.Buffer
	imports := 0
	for i := 0; i < 2; i++ {
		got, e := client.Pull(ctx, func(_ context.Context, _ RejoinOffer, r io.Reader) error {
			imports++
			_, err := io.Copy(&b, r)
			return err
		})
		if e == nil || got != (RejoinOffer{}) || imports != i {
			t.Fatal("stale export", i, imports, e)
		}
	}
	if b.String() != "stale" {
		t.Fatal("failed to exercise late refusal")
	}
	cancel()
	<-done
}
