// Generate a disposable signed handoff for the isolated Linux installer test.
package main

import (
	"crypto/ed25519"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"time"

	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/nodeidentity"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	dir := os.Args[1]
	read := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join(dir, "real-config", name))
		must(err)
		return raw
	}
	write := func(name string, value any) {
		raw, err := json.Marshal(value)
		must(err)
		must(os.WriteFile(filepath.Join(dir, name+".json"), raw, 0600))
	}
	var cfg struct {
		Address   string
		Target    hapgprimary.PowerTarget
		ExpiresAt time.Time
	}
	must(json.Unmarshal(read("management.json"), &cfg))
	leaf, _ := pem.Decode(read("management-server.crt"))
	old := cfg.Target.Previous
	next := old
	next.Seat, next.Revision, next.Timeline, next.Lease = "B", 9, 2, 9007199254740993
	key, signer, err := ed25519.GenerateKey(nil)
	must(err)
	witness, _, err := ed25519.GenerateKey(nil)
	must(err)
	now := time.Now().UTC().Add(-time.Minute)
	g := hapgprimary.WriterGrant{Strict: true, Generation: 1, Manifest: strings.Repeat("a", 64), IssuedAt: now, ExpiresAt: now.Add(time.Second), Proof: hapgprimary.HandoffEvidence{Previous: old, Current: next, OldWriterIsolated: true, Synchronous: true, FlushLSN: 100, ReplayLSN: 100, ReplayTimeline: old.Timeline}}
	must(g.Sign(signer))
	write("grant", g)
	target := hapgprimary.PowerTarget{Previous: next, Host: "fixture-b", Volume: "fixture-vol-b"}
	peers := []map[string]string{{"address": "127.0.0.1:18100", "peerSHA256": strings.Repeat("c", 64)}}
	write("plan", map[string]any{"grantKey": key, "manifest": g.Manifest, "generation": g.Generation, "strict": g.Strict, "host": target.Host, "volume": target.Volume, "seat": next.Seat, "peers": peers})
	write("witness", map[string]any{"target": target, "expiresAt": cfg.ExpiresAt, "witness": witness, "peers": peers,
		"management": map[string]string{"address": cfg.Address, "serverName": "localhost", "peerSHA256": nodeidentity.Fingerprint(leaf.Bytes)},
		"dcsMember":  "dcs-a", "dcsHosts": map[string]string{"dcs-a": "10.0.0.1", "dcs-b": "10.0.0.2", "dcs-c": "10.0.0.3"}})
}
