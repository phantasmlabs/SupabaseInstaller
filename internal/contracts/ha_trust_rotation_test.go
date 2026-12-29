package contracts

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTrustRotationEnvelope(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	server := strings.Repeat("3", 32)
	a := HATrustRequest{ID: strings.Repeat("1", 32), ServerID: server, Scope: "sbi-ha-" + server, ManifestSHA256: strings.Repeat("f", 64), Seat: "C", NodeID: "node-c", Generation: 2, Action: "check", ExpiresAt: now.Add(time.Hour), SHA256: strings.Repeat("a", 64)}
	b := a
	b.ID, b.SHA256, b.ExpiresAt = strings.Repeat("2", 32), strings.Repeat("b", 64), now.Add(2*time.Hour)
	q := HATrustRotationRequest{Current: a, Next: b, Action: "stage"}
	raw, _ := json.Marshal(q)
	if _, ok := DecodeHATrustRotationRequest(raw, now); !ok {
		t.Fatal("valid stage")
	}
	for _, bad := range [][]byte{
		append([]byte(" "), raw...),
		bytes.Replace(raw, []byte(`"current":`), []byte(`"extra":null,"current":`), 1),
		bytes.Replace(raw, []byte(`"action":"stage"`), []byte(`"action":"check","action":"stage"`), 1),
	} {
		if _, ok := DecodeHATrustRotationRequest(bad, now); ok {
			t.Fatal("accepted ambiguous request")
		}
	}
	for _, change := range []func(*HATrustRotationRequest){
		func(r *HATrustRotationRequest) { r.Next.Generation++ },
		func(r *HATrustRotationRequest) { r.Next.Seat = "B" },
		func(r *HATrustRotationRequest) { r.Next.NodeID = "node-a" },
		func(r *HATrustRotationRequest) { r.Next.ManifestSHA256 = strings.Repeat("c", 64) },
		func(r *HATrustRotationRequest) { r.Next.ID = r.Current.ID },
		func(r *HATrustRotationRequest) { r.Next.ExpiresAt = r.Current.ExpiresAt },
		func(r *HATrustRotationRequest) { r.Current.Action = "remove" },
		func(r *HATrustRotationRequest) { r.Current.Files = map[string][]byte{} },
		func(r *HATrustRotationRequest) { r.Action = "check" },
		func(r *HATrustRotationRequest) { r.Digest = strings.Repeat("a", 64) },
	} {
		bad := q
		change(&bad)
		if bad.ValidAt(now) {
			t.Fatal("invalid rotation accepted")
		}
	}
}
