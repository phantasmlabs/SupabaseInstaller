package contracts

import (
	"bytes"
	"strings"
	"testing"
)

func TestHAFunctionBundle(t *testing.T) {
	src, err := PackHAFunction(map[string]string{"util.ts": "你好", "index.ts": "import './util.ts'"})
	if err != nil || ValidHAFunctionSource(src) || !ValidHAFunctionArtifact(src) {
		t.Fatal(err)
	}
	files, err := UnpackHAFunction(src)
	if err != nil || string(files["util.ts"]) != "你好" {
		t.Fatal(err)
	}
	other, err := PackHAFunction(map[string]string{"index.ts": "import './util.ts'", "util.ts": "你好"})
	if err != nil || !bytes.Equal(src, other) {
		t.Fatal("unstable artifact")
	}
	for _, name := range []string{"../a.ts", "a/b.ts", "a.ts,ro", "a.js", "a.ts\n", "x\\b.ts", "index.ts", "a\x00b.ts"} {
		if _, err := PackHAFunction(map[string]string{"index.ts": "a", name: "b"}); err == nil {
			t.Fatal(name)
		}
	}
	for _, raw := range [][]byte{src[:len(src)-1], append(bytes.Clone(src), 0), []byte(bundlePrefix + "z.ts\x00a\x00index.ts\x00b\x00"), []byte(bundlePrefix + "index.ts\x00a\x00index.ts\x00a\x00")} {
		if ValidHAFunctionArtifact(raw) {
			t.Fatal("noncanonical artifact")
		}
	}
	if _, err := PackHAFunction(map[string]string{"index.ts": "a", "a.ts": strings.Repeat("x", MaxHAFunctionSourceBytes)}); err == nil {
		t.Fatal("missing combined limit")
	}
}
