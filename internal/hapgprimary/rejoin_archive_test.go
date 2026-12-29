package hapgprimary

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRejoinCodec(t *testing.T) {
	python, e := exec.LookPath("python3")
	if e != nil {
		t.Skip("requires Python")
	}
	run := func(mode, root string, input []byte) ([]byte, error) {
		cmd := exec.CommandContext(t.Context(), python, "-I", "-B", "-c", archiveScript, mode, root)
		cmd.Stdin = bytes.NewReader(input)
		return cmd.Output()
	}
	src := t.TempDir()
	for _, name := range []string{"global", "pg_tblspc"} {
		if e := os.Mkdir(filepath.Join(src, name), 0700); e != nil {
			t.Fatal(e)
		}
	}
	data := bytes.Repeat([]byte("payload"), 60000)
	for name, b := range map[string][]byte{"global/pg_control": data, "PG_VERSION": []byte("17\n"), "standby.signal": {}} {
		if e := os.WriteFile(filepath.Join(src, name), b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	raw, e := run("export", src, nil)
	if e != nil {
		t.Fatal(e)
	}
	dest := t.TempDir()
	if _, e = run("import", dest, raw); e != nil {
		t.Fatal(e)
	}
	got, e := os.ReadFile(filepath.Join(dest, "global/pg_control"))
	if e != nil || !bytes.Equal(got, data) {
		t.Fatal("corrupt copy")
	}
	if _, e = run("import", dest, raw); e == nil {
		t.Fatal("nonempty destination")
	}
	for _, in := range [][]byte{raw[:len(raw)-1], append(bytes.Clone(raw), 1)} {
		if _, e := run("import", t.TempDir(), in); e == nil {
			t.Fatal("framing")
		}
	}
	for _, name := range []string{"../outside", "/absolute", "global/../control", "./PG_VERSION"} {
		b := make([]byte, 10)
		binary.BigEndian.PutUint16(b, uint16(len(name)))
		binary.BigEndian.PutUint64(b[2:], 1)
		if _, e = run("import", t.TempDir(), append(b, name...)); e == nil {
			t.Fatal(name)
		}
	}
	if e = os.Symlink("PG_VERSION", filepath.Join(src, "link")); e != nil {
		t.Fatal(e)
	}
	if _, e = run("export", src, nil); e == nil {
		t.Fatal("symlink")
	}
}
