package hatruststore

import (
	"context"
	"net/netip"
	"strings"
	"testing"
)

func TestPatroniStatusBinding(t *testing.T) {
	p := PatroniRuntime{SystemID: "123", Role: "primary"}
	want := patroniIdentity{scope: "scope-a", host: "pg-b"}
	raw := `{"state":"running","database_system_identifier":"123","role":"primary","dcs_last_seen":100,"patroni":{"scope":"scope-a","name":"pg-b"}}`
	if !p.validStatus([]byte(raw), want, 105) {
		t.Fatal("valid member rejected")
	}
	for before, after := range map[string]string{"running": "stopped", "123": "124", "primary": "replica", "100": "89", "scope-a": "scope-b", "pg-b": "pg-c", "{\"state": "{\"pause\":true,\"state"} {
		if p.validStatus([]byte(strings.Replace(raw, before, after, 1)), want, 105) {
			t.Fatal("accepted", after)
		}
	}
}

func TestPatroniRejectsWrongTarget(t *testing.T) {
	root, q, pg := pgFixture(t)
	p := PatroniRuntime{Endpoint: netip.MustParseAddrPort("192.0.2.1:8008"), SystemID: "123", Role: "primary", Signal: func(context.Context) error { t.Fatal("unexpected signal"); return nil }}
	if p.ReloadPatroni(t.Context(), PostgresSeat{Root: root, Pair: q, Runtime: pg}, CurrentOnly, CurrentOverlap) != errUnavailable {
		t.Fatal("accepted external endpoint")
	}
}
