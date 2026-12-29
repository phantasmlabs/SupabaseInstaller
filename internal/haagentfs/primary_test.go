package haagentfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrimaryOrdering(t *testing.T) {
	root := t.TempDir()
	const node = ".ha-work-a"
	if err := os.Mkdir(filepath.Join(root, node), 0700); err != nil {
		t.Fatal(err)
	}
	work, dcs, op := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	proof := make([]byte, 32)
	ok := func() error { return nil }
	verify := func(int, bool) error { return nil }
	quorum := func(action string, inner func() error) error {
		return WithDCS(t.Context(), root, node, work, action, dcs, proof, verify, inner)
	}
	primary := func(action string, fn func() error) error {
		apply := func() error { return WithPrimary(t.Context(), root, node, work, action, op, proof, fn) }
		if action == "stop" {
			return apply()
		}
		return quorum("check", apply)
	}
	if err := quorum("start", ok); err != nil {
		t.Fatal(err)
	}
	lost := errors.New("lost reply")
	fail := func() error { return lost }
	never := func() error { t.Fatal("unexpected runtime mutation"); return nil }
	if primary("check", never) == nil || primary("start", fail) != lost || quorum("stop", never) == nil {
		t.Fatal("failed start did not keep pin")
	}
	if primary("check", ok) != nil || primary("stop", fail) != lost || quorum("stop", never) == nil {
		t.Fatal("failed stop released pin")
	}
	if primary("start", never) == nil || primary("stop", ok) != nil || primary("stop", ok) != nil || primary("start", never) == nil {
		t.Fatal("accepted stale start or rejected stop replay")
	}
	op = strings.Repeat("d", 32)
	if primary("stop", ok) != nil || primary("start", never) == nil {
		t.Fatal("stop did not cancel late start")
	}
	if quorum("stop", ok) != nil {
		t.Fatal("did not release quorum")
	}
}
