package hatruststore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDCSTrustLifecycle(t *testing.T) {
	root, r := t.TempDir(), request(t, time.Now())
	first, next := strings.Repeat("1", 32), strings.Repeat("2", 32)
	must(t, Apply(t.Context(), root, r))
	ops := func(step, id string, fn func() error) error {
		return WithDCS(t.Context(), root, as(r, "check"), step, id, fn)
	}
	ok := func() error { return nil }
	fail := func() error { return errors.New("lost reply") }
	must(t, ops("probe", first, ok))
	if ops("start", first, fail) == nil {
		t.Fatal("lost failure")
	}
	refused(t, root, as(r, "remove"))
	must(t, ops("start", first, ok))
	must(t, ops("check", first, ok))
	if ops("stop", first, fail) == nil {
		t.Fatal("lost stop failure")
	}
	refused(t, root, as(r, "remove"))
	must(t, ops("stop", first, ok))
	if ops("start", first, ok) == nil {
		t.Fatal("stale operation restarted")
	}
	must(t, ops("start", next, ok))
	path := filepath.Join(location(root, r), "client.key")
	must(t, os.Remove(path))
	if ops("check", next, ok) == nil {
		t.Fatal("accepted incomplete credentials")
	}
	must(t, ops("stop", next, ok))
	must(t, Apply(t.Context(), root, as(r, "remove")))
	must(t, ops("stop", next, ok))
}

func TestDCSExpiredTrustCanStop(t *testing.T) {
	root, r := t.TempDir(), request(t, time.Now().Add(-25*time.Hour))
	op := strings.Repeat("3", 32)
	called := 0
	run := func() error { called++; return nil }
	if WithDCS(t.Context(), root, as(r, "check"), "start", op, run) == nil {
		t.Fatal("accepted expired trust")
	}
	must(t, WithDCS(t.Context(), root, as(r, "check"), "stop", op, run))
	if called != 1 {
		t.Fatal("failed to stop expired operation")
	}
}
