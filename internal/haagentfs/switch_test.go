package haagentfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSwitchEpoch(t *testing.T) {
	root := t.TempDir()
	node := ".ha-work-a"
	if err := os.Mkdir(filepath.Join(root, node), 0700); err != nil {
		t.Fatal(err)
	}
	work, first, second := strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32)
	check := func(op string, epoch int64, seal, want bool) {
		t.Helper()
		if err := ClaimSwitch(root, node, work, op, epoch, seal); (err == nil) != want {
			t.Fatalf("epoch %d seal %v want success %v: %v", epoch, seal, want, err)
		}
	}
	check(first, 1, false, true)
	check(first, 1, false, true)
	check(second, 1, false, false)
	check(first, 1, true, true)
	check(first, 1, true, true)
	check(first, 1, false, false)
	check(first, 2, false, true)
	check(second, 3, false, true)
	check(first, 1, true, false)
	if err := os.WriteFile(filepath.Join(root, node, work+".switch"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	check(second, 4, false, false)
}

func TestCheckSwitchIdle(t *testing.T) {
	root, node := t.TempDir(), ".ha-work-b"
	dir := filepath.Join(root, node)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	work, first, other := strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32)
	check := func(op string, epoch int64, want bool) {
		t.Helper()
		if err := CheckSwitchIdle(root, node, work, op, epoch); (err == nil) != want {
			t.Fatal(op, epoch, want, err)
		}
	}
	check(first, 10, true)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("read-only check created state", err)
	}
	if err := ClaimSwitch(root, node, work, first, 10, false); err != nil {
		t.Fatal(err)
	}
	check(first, 10, false)
	check(other, 11, false)
	if err := ClaimSwitch(root, node, work, first, 10, true); err != nil {
		t.Fatal(err)
	}
	check(first, 10, true)
	check(other, 11, true)
	check(first, 9, false)
	check(other, 10, false)
	if err := os.WriteFile(filepath.Join(dir, work+".switch"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	check(first, 10, false)
}

func TestSwitchConfirmationRequiresExactSeal(t *testing.T) {
	root, node := t.TempDir(), ".ha-work-a"
	if err := os.Mkdir(filepath.Join(root, node), 0700); err != nil {
		t.Fatal(err)
	}
	work, op := strings.Repeat("1", 32), strings.Repeat("2", 32)
	check := func(id string, n int64, want bool) {
		t.Helper()
		if (CheckSwitchConfirmed(root, node, work, id, n) == nil) != want {
			t.Fatal(id, n, want)
		}
	}
	check(op, 2, false)
	for _, seal := range []bool{false, true} {
		if err := ClaimSwitch(root, node, work, op, 2, seal); err != nil {
			t.Fatal(err)
		}
		check(op, 2, seal)
		check(op, 1, false)
		check(op, 3, false)
		check(work, 2, false)
	}
}
