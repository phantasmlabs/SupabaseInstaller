package haagentfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriterPinsDatabaseDuringUncertainStartAndShutdown(t *testing.T) {
	testServicePin(t, false)
}

func TestAppPinsWriterAndDatabaseDuringUncertainStartAndShutdown(t *testing.T) {
	testServicePin(t, true)
}

func testServicePin(t *testing.T, app bool) {
	t.Helper()
	pin := WithWriter
	if app {
		pin = WithApp
	}
	root := t.TempDir()
	const node = ".ha-work-a"
	if err := os.Mkdir(filepath.Join(root, node), 0700); err != nil {
		t.Fatal(err)
	}
	work, primary, operation := strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32)
	proof := make([]byte, 32)
	ok := func() error { return nil }
	lost := errors.New("connection lost")
	fail := func() error { return lost }
	never := func() error { t.Fatal("unexpected side effect"); return nil }
	db := func(action string, fn func() error) error {
		return WithPrimary(t.Context(), root, node, work, action, primary, proof, fn)
	}
	service := func(action string, fn func() error) error {
		return pin(t.Context(), root, node, work, action, operation, proof, fn)
	}
	if db("start", ok) != nil || service("probe", ok) != nil || service("start", fail) != lost {
		t.Fatal("start not attempted")
	}
	if app && WithWriter(t.Context(), root, node, work, "stop", strings.Repeat("4", 32), proof, never) == nil {
		t.Fatal("writer stopped with app pinned")
	}
	if db("stop", never) == nil || service("stop", fail) != lost || db("stop", never) == nil {
		t.Fatal("lost service pin")
	}
	if service("start", never) == nil || service("stop", ok) != nil || service("stop", ok) != nil || db("stop", ok) != nil {
		t.Fatal("shutdown not idempotent")
	}
	if service("start", never) == nil {
		t.Fatal("stale service resurrected")
	}
}

func TestGatewayProtectsAppAcrossLostReplies(t *testing.T) {
	root := t.TempDir()
	const node = ".ha-work-a"
	if err := os.Mkdir(filepath.Join(root, node), 0700); err != nil {
		t.Fatal(err)
	}
	work, app, gateway := strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32)
	proof := make([]byte, 32)
	ok := func() error { return nil }
	lost := errors.New("lost reply")
	fail := func() error { return lost }
	never := func() error { t.Fatal("unexpected runtime change"); return nil }
	control := func(action string, fn func() error) error {
		return WithGateway(t.Context(), root, node, work, action, gateway, proof, fn)
	}
	stop := func(fn func() error) error { return WithApp(t.Context(), root, node, work, "stop", app, proof, fn) }
	if WithApp(t.Context(), root, node, work, "start", app, proof, ok) != nil || control("start", fail) != lost {
		t.Fatal("missing startup")
	}
	if stop(never) == nil || control("stop", fail) != lost || stop(never) == nil {
		t.Fatal("gateway pin lost")
	}
	if control("start", never) == nil || control("stop", ok) != nil || control("stop", ok) != nil || stop(ok) != nil {
		t.Fatal("could not finish cleanup")
	}
}
