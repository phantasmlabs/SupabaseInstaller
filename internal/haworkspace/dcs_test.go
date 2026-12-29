package haworkspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDCSLifecycle(t *testing.T) {
	root, r := t.TempDir(), request(t, "A")
	first, next := strings.Repeat("1", 32), strings.Repeat("2", 32)
	must(t, Apply(t.Context(), root, r))
	dir := location(root, r)
	etcd := filepath.Join(dir, "etcd")
	data := filepath.Join(etcd, "member")
	ops := func(step, id string, fn func() error) error {
		return WithDCS(t.Context(), root, action(r, "check"), step, id, fn)
	}
	ok := func() error { return nil }
	fail := func() error { return errors.New("lost reply") }
	reject := func(step, id string) {
		t.Helper()
		if ops(step, id, func() error { t.Fatal("unexpected runtime action", step, id); return nil }) == nil {
			t.Fatal("accepted invalid action")
		}
	}
	reject("start", "../bad")
	reject("check", first)
	must(t, ops("probe", first, ok))
	must(t, os.WriteFile(data, []byte("foreign"), 0600))
	reject("start", first)
	must(t, os.Remove(data))
	if ops("start", first, fail) == nil {
		t.Fatal("lost failure")
	}
	refuse(t, root, action(r, "remove"))
	reject("start", next)
	reject("stop", next)
	must(t, ops("start", first, func() error { return os.WriteFile(data, []byte("member"), 0600) }))
	must(t, ops("check", first, ok))
	must(t, ops("start", first, ok))
	if ops("stop", first, fail) == nil {
		t.Fatal("lost stop failure")
	}
	reject("start", first)
	reject("start", next)
	must(t, ops("stop", first, ok))
	must(t, ops("stop", first, ok))
	reject("start", first)
	refuse(t, root, action(r, "remove"))
	refuse(t, root, action(r, "check"))
	must(t, ops("probe", next, ok))
	must(t, ops("start", next, ok))
	must(t, ops("check", next, ok))
	reject("stop", first)
	for _, leaf := range []string{"pgdata", "pgconfig"} {
		path := filepath.Join(dir, leaf, "data")
		must(t, os.WriteFile(path, []byte("unknown"), 0600))
		reject("check", next)
		must(t, os.Remove(path))
	}
	moved := filepath.Join(filepath.Dir(dir), "old")
	must(t, os.Rename(etcd, moved))
	must(t, os.Mkdir(etcd, 0700))
	reject("check", next)
	must(t, ops("stop", next, ok))
	reject("start", strings.Repeat("3", 32))
	if got, err := os.ReadFile(filepath.Join(moved, "member")); err != nil || string(got) != "member" {
		t.Fatal("lost data")
	}
}

func TestDCSStopOvertakesStart(t *testing.T) {
	root, r := t.TempDir(), request(t, "C")
	first, next := strings.Repeat("1", 32), strings.Repeat("2", 32)
	ops := func(step, id string) error {
		return WithDCS(t.Context(), root, action(r, "check"), step, id, func() error { return nil })
	}
	must(t, ops("stop", first))
	must(t, Apply(t.Context(), root, r))
	if ops("start", first) == nil {
		t.Fatal("delayed start")
	}
	must(t, ops("start", next))
	must(t, ops("stop", next))
	must(t, Apply(t.Context(), root, action(r, "remove")))
}

func TestDCSLockAndOwner(t *testing.T) {
	root, r := t.TempDir(), request(t, "B")
	first, next := strings.Repeat("5", 32), strings.Repeat("6", 32)
	must(t, Apply(t.Context(), root, r))
	op := func(step, id string, fn func() error) error {
		return WithDCS(t.Context(), root, action(r, "check"), step, id, fn)
	}
	ok := func() error { return nil }
	must(t, op("start", first, func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		if Apply(ctx, root, action(r, "remove")) == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatal("cleanup not locked through callback")
		}
		return os.WriteFile(filepath.Join(location(root, r), "etcd", "member"), []byte("keep"), 0600)
	}))
	must(t, op("stop", first, ok))
	owner := location(root, r) + ".dcs-owner"
	must(t, os.WriteFile(owner, make([]byte, 32), 0600))
	if op("start", next, ok) == nil {
		t.Fatal("ignored corrupt owner record")
	}
	must(t, os.Remove(owner))
	if op("start", next, ok) == nil {
		t.Fatal("adopted data without owner record")
	}
}
