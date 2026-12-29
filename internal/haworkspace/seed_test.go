package haworkspace

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

func TestSeedIntentSurvivesRuntimeReplacement(t *testing.T) {
	root, w := t.TempDir(), request(t, "A")
	must(t, Apply(t.Context(), root, w))
	w.Action = "check"
	trust := contracts.HATrustRequest{ID: strings.Repeat("d", 32), ServerID: w.ServerID, ManifestSHA256: w.ManifestSHA256, Scope: w.Scope, NodeID: w.NodeID, Seat: "A", Generation: w.Generation, Action: "check", ExpiresAt: time.Now().Truncate(time.Second).Add(time.Hour), SHA256: strings.Repeat("f", 64)}
	req := contracts.HASeedRequest{RequireTLS: true, ID: strings.Repeat("3", 32), Action: "initialize", DCS: contracts.HADCSRequest{ID: strings.Repeat("4", 32), Action: "check", Workspace: w, Trust: trust}, Password: base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("x", 32))), JWTSecret: base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("y", 32)))}
	if !req.ValidAt(time.Now()) || strings.Contains(fmt.Sprintf("%+v", req), req.Password) {
		t.Fatal("invalid seed format")
	}
	raw, _ := json.Marshal(req)
	if _, ok := contracts.DecodeHASeedRequest(raw, time.Now()); !ok {
		t.Fatal("round trip")
	}
	if _, ok := contracts.DecodeHASeedRequest(append(raw, ' '), time.Now()); ok {
		t.Fatal("noncanonical input")
	}
	for _, change := range []func(*contracts.HASeedRequest){
		func(r *contracts.HASeedRequest) { r.Action = "check" },
		func(r *contracts.HASeedRequest) { r.Action = "probe" },
		func(r *contracts.HASeedRequest) { r.Password = r.JWTSecret },
		func(r *contracts.HASeedRequest) { r.DCS.Trust.Generation++ },
		func(r *contracts.HASeedRequest) { r.DCS.Action = "start" },
		func(r *contracts.HASeedRequest) {
			r.DCS.Trust.ExpiresAt = time.Now().Truncate(time.Second).Add(time.Minute)
		},
	} {
		invalid := req
		change(&invalid)
		if invalid.ValidAt(time.Now()) {
			t.Fatal("unsafe initialization accepted")
		}
	}
	claim := func(r contracts.HASeedRequest, first bool) {
		t.Helper()
		err := WithDCS(t.Context(), root, w, "check", r.DCS.ID, func() error {
			got, err := ClaimSeed(root, r, "img")
			if got != first {
				t.Fatal("wrong exclusive claim")
			}
			return err
		})
		must(t, err)
	}
	ok := func() error { return nil }
	must(t, WithDCS(t.Context(), root, w, "start", req.DCS.ID, ok))
	claim(req, true)
	probe := req
	probe.Action, probe.Password, probe.JWTSecret = "probe", "", ""
	if _, err := ClaimSeed(root, probe, "img"); err == nil {
		t.Fatal("allowed redelivery after a prior attempt")
	}
	claim(req, false)
	must(t, WithDCS(t.Context(), root, w, "stop", req.DCS.ID, ok))
	refuse(t, root, action(w, "remove"))
	req.DCS.ID = strings.Repeat("5", 32)
	req.DCS.Trust.ID, req.DCS.Trust.SHA256 = strings.Repeat("e", 32), strings.Repeat("b", 64)
	must(t, WithDCS(t.Context(), root, w, "start", req.DCS.ID, ok))
	claim(req, false)
	req.ID = strings.Repeat("6", 32)
	if _, err := ClaimSeed(root, req, "img"); err == nil {
		t.Fatal("second operation claimed the same server")
	}
	// A new DCS run must still bind deletion to the original seed and image.
	must(t, WithDCS(t.Context(), root, w, "stop", req.DCS.ID, ok))
	q := contracts.HAPurgeRequest{Workspace: w, RunID: req.DCS.ID, HoldID: strings.Repeat("7", 32), SeedID: req.ID, SystemID: "123", Action: "purge"}
	calls := 0
	volumes := func(claimed, resume, remove bool) error {
		if !claimed {
			t.Fatal("seed claim missing")
		}
		calls++
		return nil
	}
	if Purge(t.Context(), root, q, "img", "", volumes) == nil {
		t.Fatal("wrong seed")
	}
	q.SeedID = probe.ID
	if Purge(t.Context(), root, q, "other", "", volumes) == nil || calls != 0 {
		t.Fatal("wrong image")
	}
	must(t, Purge(t.Context(), root, q, "img", "", volumes))
	if calls != 2 {
		t.Fatal("expected inventory and removal")
	}
	must(t, Apply(t.Context(), root, action(w, "remove")))
	refuse(t, root, action(w, "prepare"))

}
