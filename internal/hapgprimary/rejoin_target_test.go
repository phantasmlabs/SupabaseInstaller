package hapgprimary

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func targetFixture(t *testing.T) (RejoinTarget, HandoffEvidence, CleanStandby) {
	p, q, r, previous, _, h, _ := rewindFixture(t)
	q.Action = "ready"
	r.Root = t.TempDir()
	d := EtcdVacancyObserver{Previous: previous, Member: "dcs-b", StrictSync: true, Roots: x509.NewCertPool(), Client: tls.Certificate{Certificate: [][]byte{{1}}}}
	x := RejoinTarget{Runner: r, Request: q, DCS: d, Password: []byte(p.Password), RootKey: p.RootKey, MinReplay: h.ReplayLSN, Guard: func(context.Context, HandoffEvidence) error { return ErrOldWriter }}
	pin := CleanStandby{Volume: previous.Scope + "-rejoin-b-" + strings.Repeat("f", 32) + "-data", Binding: strings.Repeat("c", 64), Seat: previous.Seat, Leader: h.Current}
	return x, h, pin
}

func TestRejoinTargetAdmission(t *testing.T) {
	x, h, pin := targetFixture(t)
	if !x.valid(h) || !importedSeat(pin, h) {
		t.Fatal("valid delivery rejected")
	}
	if strings.Contains(fmt.Sprintf("%+v", x), string(x.Password)) {
		t.Fatal("credentials in logs")
	}
	if _, err := x.Join(t.Context(), h, pin); err == nil {
		t.Fatal("witness required")
	}
	for _, mutate := range []func(*RejoinTarget){
		func(x *RejoinTarget) { x.RootKey = nil }, func(x *RejoinTarget) { x.Password = nil }, func(x *RejoinTarget) { x.MinReplay-- },
		func(x *RejoinTarget) { x.DCS.Previous.Revision++ }, func(x *RejoinTarget) { x.DCS.StrictSync = false }, func(x *RejoinTarget) { x.Guard = nil },
		func(x *RejoinTarget) { x.Request.Target = "B" }, func(x *RejoinTarget) { x.Runner.Root = "/" }, func(x *RejoinTarget) { x.Runner.Image = "latest" },
	} {
		bad := x
		mutate(&bad)
		if bad.valid(h) {
			t.Fatal("unsafe enrollment")
		}
	}
	for _, name := range []string{h.Current.Scope + "-data-b", strings.Replace(pin.Volume, "-b-", "-a-", 1), pin.Volume + "/..", strings.Repeat("c", 32)} {
		v := pin
		v.Volume = name
		if importedSeat(v, h) {
			t.Fatal("foreign volume", name)
		}
	}
	q := x.Request
	cfg, err := restrictedConfig(contracts.HAPrimaryRequest{ID: q.PrimaryID, DCS: q.DCS, SeedID: q.SeedID, SystemID: q.SystemID, Action: "start", Password: string(x.Password)})
	var settings struct {
		Name       string
		Tags       map[string]bool
		PostgreSQL map[string]any
	}
	if err != nil || json.Unmarshal(cfg, &settings) != nil || settings.Name != "pg-b" || !settings.Tags["nofailover"] || !settings.Tags["noloadbalance"] || settings.PostgreSQL["pre_promote"] != "/bin/false" {
		t.Fatal("unsafe target configuration")
	}
}

func TestRejoinTargetChecksBothLeases(t *testing.T) {
	x, h, _ := targetFixture(t)
	s := x.seat(h)
	row := func(data string, lease, created int64) dcsRead {
		return dcsRead{Count: 1, KVs: []dcsKV{{Value: []byte(data), Created: created, Modified: created, Lease: lease}}}
	}
	current := h.Current
	snapshot := func() []dcsRead {
		return []dcsRead{
			row("pg-c", current.Lease, current.Revision), row(current.SystemID, 0, 1),
			row(`{"synchronous_mode":true,"synchronous_mode_strict":true,"synchronous_node_count":1}`, 0, 2), {}, {},
			row(`{"role":"primary","state":"running","timeline":2}`, current.Lease, 7),
			row(`{"role":"replica","tags":{"nofailover":true,"noloadbalance":true}}`, 99, current.Revision+2),
		}
	}
	a := s.target
	rows := snapshot()
	if a.accept(s, rows, false) {
		t.Fatal("existing member")
	}
	rows[6] = dcsRead{}
	if !a.accept(s, rows, false) || !a.accept(s, snapshot(), true) {
		t.Fatal("registration rejected")
	}
	for _, mutate := range []func([]dcsRead){
		func(v []dcsRead) { v[0].KVs[0].Modified++ },
		func(v []dcsRead) { v[1].KVs[0].Value = []byte("42") },
		func(v []dcsRead) { v[2] = row("{}", 0, 8) },
		func(v []dcsRead) { v[3] = row("{}", 0, 8) },
		func(v []dcsRead) { v[4] = row("{}", 0, 8) },
		func(v []dcsRead) { v[5].KVs[0].Lease++ },
		func(v []dcsRead) { v[5].KVs[0].Value = []byte(`{"role":"primary","state":"running","timeline":3}`) },
		func(v []dcsRead) { v[6].KVs[0].Lease = h.Previous.Lease },
		func(v []dcsRead) { v[6].KVs[0].Created++ },
	} {
		rows := snapshot()
		mutate(rows)
		if a.accept(s, rows, true) {
			t.Fatal("unsafe handoff")
		}
	}
}

func TestRejoinTargetReplay(t *testing.T) {
	s := localSeat{minReplay: 40, boot: 9}
	raw := func(replay, flush, boot int, eligible bool) []byte {
		return fmt.Appendf(nil, "{\"started\":%d,\"replay\":%d,\"eligible\":%t}\n%d\n", boot, replay, eligible, flush)
	}
	if _, err := s.decodeTarget(raw(42, 41, 9, false)); err != nil {
		t.Fatal(err)
	}
	for _, v := range [][]byte{nil, raw(39, 38, 9, false), raw(42, 43, 9, false), raw(42, 40, 8, false), raw(42, 41, 9, true), raw(42, 0, 9, false)} {
		if _, err := s.decodeTarget(v); err == nil {
			t.Fatal("accepted invalid replay")
		}
	}
}
