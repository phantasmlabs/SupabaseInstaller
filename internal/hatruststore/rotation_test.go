package hatruststore

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
)

func rotationPair(t *testing.T, pg bool) (string, contracts.HATrustRequest, contracts.HATrustRequest) {
	t.Helper()
	root := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	makeOne := func(id string, at time.Time) contracts.HATrustRequest {
		r := request(t, at)
		r.ID = strings.Repeat(id, 32)
		if pg {
			sql, err := hapki.IssuePostgres(r.Scope, at)
			must(t, err)
			maps.Copy(r.Files, sql[1])
			r.SHA256 = contracts.HATrustDigest(r.Files)
		}
		must(t, Apply(t.Context(), root, r))
		return as(r, "check")
	}
	return root, makeOne("1", now.Add(-time.Hour)), makeOne("2", now)
}

func TestStageAndCheckRotation(t *testing.T) {
	root, a, b := rotationPair(t, true)
	path := filepath.Join(filepath.Dir(location(root, a)), rotationName(a, b))
	if _, err := CheckRotation(t.Context(), root, a, b, strings.Repeat("3", 64)); err != errUnavailable {
		t.Fatal("accepted missing overlap")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("check created a record")
	}
	var wg sync.WaitGroup
	var receipts [3]string
	for i := range receipts {
		wg.Go(func() {
			digest, err := StageRotation(t.Context(), root, a, b)
			if err != nil {
				t.Error(err)
			}
			receipts[i] = digest
		})
	}
	wg.Wait()
	if len(receipts[0]) != 64 || receipts[0] != receipts[1] || receipts[0] != receipts[2] {
		t.Fatal("unstable receipt")
	}
	st, err := os.Stat(path)
	must(t, err)
	if st.Mode().Perm() != 0600 {
		t.Fatal("unsafe mode")
	}
	raw, err := os.ReadFile(path)
	must(t, err)
	var stored struct {
		Current, Next []byte
		Roots         map[string][]byte
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	must(t, dec.Decode(&stored))
	if !bytes.Equal(stored.Current, binding(a)) || !bytes.Equal(stored.Next, binding(b)) {
		t.Fatal("wrong binding")
	}
	roots, err := CheckRotation(t.Context(), root, a, b, receipts[0])
	must(t, err)
	if len(roots) != 4 || !maps.EqualFunc(roots, stored.Roots, bytes.Equal) {
		t.Fatal("wrong roots")
	}
	for k, v := range roots {
		if !strings.HasSuffix(k, "-ca.crt") || bytes.Count(v, []byte("BEGIN CERTIFICATE")) != 2 || bytes.Contains(v, []byte("PRIVATE")) {
			t.Fatal("unexpected file", k)
		}
		clear(v)
	}
	must(t, Apply(t.Context(), root, a))
	must(t, Apply(t.Context(), root, b))
	if _, err := CheckRotation(t.Context(), root, a, b, receipts[0]); err != nil {
		t.Fatal(err)
	}
	must(t, Apply(t.Context(), root, as(a, "remove")))
	if _, err := CheckRotation(t.Context(), root, a, b, receipts[0]); err != errUnavailable {
		t.Fatal("accepted retired generation")
	}
	must(t, Apply(t.Context(), root, b))
}

func TestRotationRejectsChanges(t *testing.T) {
	root, a, b := rotationPair(t, false)
	receipt, err := StageRotation(t.Context(), root, a, b)
	must(t, err)
	for _, wrong := range []string{"", strings.Repeat("a", 64)} {
		if _, err := CheckRotation(t.Context(), root, a, b, wrong); err != errUnavailable {
			t.Fatal("accepted unpinned receipt")
		}
	}
	for _, field := range []string{"seat", "manifest", "generation", "digest", "action", "expiry", "reversed"} {
		x, y := a, b
		switch field {
		case "seat":
			y.Seat = "C"
		case "manifest":
			y.ManifestSHA256 = strings.Repeat("e", 64)
		case "generation":
			y.Generation++
		case "digest":
			y.SHA256 = x.SHA256
		case "action":
			y.Action = "remove"
		case "expiry":
			y.ExpiresAt = x.ExpiresAt
		case "reversed":
			x, y = y, x
		}
		if _, err := StageRotation(t.Context(), root, x, y); err != errUnavailable {
			t.Fatal("accepted", field)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := StageRotation(ctx, root, a, b); err != errUnavailable {
		t.Fatal("accepted cancellation")
	}
	path := filepath.Join(filepath.Dir(location(root, a)), rotationName(a, b))
	raw, err := os.ReadFile(path)
	must(t, err)
	must(t, os.WriteFile(path, []byte("wrong"), 0600))
	if _, err := StageRotation(t.Context(), root, a, b); err != errUnavailable {
		t.Fatal("repaired corrupt record")
	}
	if _, err := CheckRotation(t.Context(), root, a, b, receipt); err != errUnavailable {
		t.Fatal("accepted corrupt record")
	}
	must(t, os.WriteFile(path, raw, 0600))
	must(t, os.Rename(path, path+".saved"))
	must(t, os.Symlink(path+".saved", path))
	if _, err := CheckRotation(t.Context(), root, a, b, receipt); err != errUnavailable {
		t.Fatal("followed symlink")
	}
	must(t, os.Remove(path))
	must(t, os.Rename(path+".saved", path))
	must(t, os.WriteFile(filepath.Join(location(root, b), "client.key"), []byte("bad"), 0600))
	if _, err := CheckRotation(t.Context(), root, a, b, receipt); err != errUnavailable {
		t.Fatal("accepted broken successor")
	}
}
