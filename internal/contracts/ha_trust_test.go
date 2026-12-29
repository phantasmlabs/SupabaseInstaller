package contracts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapki"
)

func TestTrustRequestPrivateProtocol(t *testing.T) {
	now := time.Now().UTC()
	sid := strings.Repeat("1", 32)
	scope := "sbi-ha-" + sid
	set, err := hapki.Issue(scope, now)
	if err != nil {
		t.Fatal(err)
	}
	defer set.Clear()
	for i, member := range set.Members {
		files := maps.Clone(member.Etcd)
		maps.Copy(files, member.Patroni)
		r := HATrustRequest{ID: strings.Repeat("2", 32), ServerID: sid, Scope: scope, Seat: string(rune('A' + i)),
			ManifestSHA256: strings.Repeat("c", 64), NodeID: "n", Generation: 1, Action: "install", SHA256: HATrustDigest(files), ExpiresAt: hapki.ExpiresAt(now), Files: files}
		raw, _ := json.Marshal(r)
		got, ok := DecodeHATrustRequest(raw, now)
		if !ok || !got.VerifyFiles(files, now) || got.ValidAt(r.ExpiresAt) {
			t.Fatal("wrong certificate validity")
		}
		if fmt.Sprintf("%#v", r) != "[redacted HA certificate request]" {
			t.Fatal("log output not redacted")
		}
		for _, suffix := range []string{`,"unknown":1}`, `,"seat":"A"}`, `,"action":"install"}`, `}{}`} {
			if _, ok := DecodeHATrustRequest(append(bytes.Clone(raw[:len(raw)-1]), suffix...), now); ok {
				t.Fatal("extra field allowed")
			}
		}
		for _, edit := range []func(*HATrustRequest){
			func(r *HATrustRequest) { r.Seat = string(rune('A' + (i+1)%3)) },
			func(r *HATrustRequest) { r.Scope = "sbi-ha-" + r.ID },
			func(r *HATrustRequest) { r.Generation = 0 },
			func(r *HATrustRequest) { r.ExpiresAt = r.ExpiresAt.Add(-time.Second) },
			func(r *HATrustRequest) { r.Files["peer.key"] = set.Members[(i+1)%3].Etcd["peer.key"] },
			func(r *HATrustRequest) {
				r.Files["client.key"] = r.Files["gateway.key"]
				r.Files["client.crt"] = r.Files["gateway.crt"]
			},
			func(r *HATrustRequest) {
				r.Files["server.crt"] = append(bytes.Clone(r.Files["server.crt"]), r.Files["server.key"]...)
			},
			func(r *HATrustRequest) { delete(r.Files, "server.crt"); r.Files["../server.crt"] = files["server.crt"] },
			func(r *HATrustRequest) { r.Files["server-ca.crt"] = r.Files["peer-ca.crt"] },
			func(r *HATrustRequest) { r.Files["client.crt"] = []byte("not PEM") },
			func(r *HATrustRequest) { r.Action = "check" },
			func(r *HATrustRequest) { r.Action = "remove" },
		} {
			bad := r
			bad.Files = maps.Clone(files)
			edit(&bad)
			bad.SHA256 = HATrustDigest(bad.Files)
			if bad.ValidAt(now) {
				t.Fatal("accepted invalid credential or role")
			}
		}
		r.Files = nil
		for _, action := range []string{"check", "probe", "remove"} {
			r.Action = action
			raw, _ := json.Marshal(r)
			if _, ok := DecodeHATrustRequest(raw, now); !ok || r.ValidAt(r.ExpiresAt) != (action == "remove") {
				t.Fatal("unexpected action expiry", action)
			}
		}
	}
}
