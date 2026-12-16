package hatruststore

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestReloadFilesRequirePinnedOverlap(t *testing.T) {
	root, a, b := rotationPair(t, true)
	ctx := t.Context()
	digest, err := StageRotation(ctx, root, a, b)
	must(t, err)
	pair := contracts.HATrustRotationRequest{Current: a, Next: b, Action: "check", Digest: digest}
	noLoad := func(map[string][]byte) error { t.Fatal("exposed material"); return nil }
	if err := WithReloadFiles(ctx, root, pair, "unknown", noLoad); err == nil {
		t.Fatal("accepted unknown phase")
	}
	bad := pair
	bad.Digest = strings.Repeat("a", 64)
	if err := WithReloadFiles(ctx, root, bad, NextOnly, noLoad); err == nil {
		t.Fatal("accepted unknown digest")
	}
	var prior []byte
	for _, phase := range []ReloadPhase{CurrentOnly, CurrentOverlap, NextOverlap, NextOnly} {
		var secret []byte
		err := WithReloadFiles(ctx, root, pair, phase, func(files map[string][]byte) error {
			secret = files["pg-server.key"]
			if len(secret) == 0 {
				t.Fatal("missing identity")
			}
			if prior == nil {
				prior = bytes.Clone(files["pg-server.crt"])
			}
			old := phase == CurrentOnly || phase == CurrentOverlap
			if old != bytes.Equal(prior, files["pg-server.crt"]) {
				t.Fatal("wrong identity", phase)
			}
			n := 1
			if phase == CurrentOverlap || phase == NextOverlap {
				n = 2
			}
			if bytes.Count(files["pg-ca.crt"], []byte("BEGIN CERTIFICATE")) != n {
				t.Fatal("wrong trust roots", phase)
			}
			return nil
		})
		must(t, err)
		if !bytes.Equal(secret, make([]byte, len(secret))) {
			t.Fatal("retained private material")
		}
	}
	err = WithReloadFiles(ctx, root, pair, NextOverlap, func(map[string][]byte) error { return errors.New("test key path") })
	if err != errUnavailable {
		t.Fatal("exposed callback error")
	}
	must(t, Apply(ctx, root, as(b, "remove")))
	if err := WithReloadFiles(ctx, root, pair, NextOnly, noLoad); err == nil {
		t.Fatal("accepted removed installation")
	}
}
