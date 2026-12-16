package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestDrillHistoryReport(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_BACKUP_ROOT", root)
	var args []string
	var first string
	for _, node := range []string{"one", "two"} {
		p := filepath.Join(t.TempDir(), "history")
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		if node == "one" {
			first = p
		}
		var failure error
		if node == "two" {
			failure = errors.New("private error")
		}
		if err := recordDrill(p, node, nil, false, false, func(io.Writer) error { return failure }); err != failure {
			t.Fatal(err)
		}
		args = append(args, "--source", node+"="+p)
	}
	var out bytes.Buffer
	if err := drillReport(args, &out); err != nil {
		t.Fatal(err)
	}
	var records []drillReportRow
	if err := json.Unmarshal(out.Bytes(), &records); err != nil || len(records) != 2 || records[0].Node != "two" || records[0].Verified || !records[1].Verified || bytes.Contains(out.Bytes(), []byte("private error")) {
		t.Fatal(err, out.String())
	}
	if drillReport(append(args, args[:2]...), io.Discard) == nil {
		t.Fatal("accepted duplicate source")
	}
	if err := os.Symlink(filepath.Join(root, "missing"), filepath.Join(first, "AAAAAAAAAAAAAAAAAAAAAAAAAA.json")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if drillReport(args, &out) == nil || out.Len() != 0 {
		t.Fatal("partial report")
	}
}
