package nodeapi

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json/v2"
	"reflect"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
)

// PrepareNextController derives an offline proposal from an independent
// controller's current enrollment. The only additions supplied by the operator
// are the two inspect requests and the returning seat's verified endpoints.
func PrepareNextController(dir, id string, generation int64, grantRaw, standbysRaw []byte) ([]byte, error) {
	var g hapgprimary.WriterGrant
	var peers []takeoverStandby
	if len(grantRaw) > 16<<10 || len(standbysRaw) > takeoverLimit ||
		json.Unmarshal(grantRaw, &g, json.RejectUnknownMembers(true)) != nil ||
		json.Unmarshal(standbysRaw, &peers, json.RejectUnknownMembers(true)) != nil || len(peers) != 2 {
		return nil, errTakeoverConfig
	}
	old, err := LoadTakeoverService(dir, "", id, generation)
	if err != nil {
		return nil, errTakeoverConfig
	}
	defer old.Close()
	c := old.cfg
	if c.Controller == nil || c.Replica != nil || g.Proof.Previous != c.DCS.Previous ||
		g.IssuedAt.After(time.Now()) || g.Verify(c.Signer.Public().(ed25519.PublicKey), g.IssuedAt) != nil {
		return nil, errTakeoverConfig
	}
	fd, err := haagentfs.OpenRoot(dir)
	if err != nil {
		return nil, errTakeoverConfig
	}
	defer unix.Close(fd)
	raw, err := haagentfs.ReadFile(fd, "takeover.json", takeoverLimit)
	defer clear(raw)
	var d takeoverDocument
	if err != nil || sha256.Sum256(raw) != c.digests["takeover.json"] || json.Unmarshal(raw, &d, json.RejectUnknownMembers(true)) != nil {
		return nil, errTakeoverConfig
	}
	w := d.Standbys[0].Request.DCS.Workspace
	if g.Manifest != w.ManifestSHA256 || g.Generation != w.Generation || g.Strict != (w.Replication == "strict_sync") {
		return nil, errTakeoverConfig
	}
	previous := d.Standbys
	// A survivor can submit just its generated inspect request. Only reuse a
	// complete pair of pinned endpoints, never infer a returning seat's peers.
	for i, peer := range peers {
		if peer.Sample != (takeoverEndpoint{}) || peer.Writer != (takeoverEndpoint{}) {
			continue
		}
		for _, prior := range previous {
			seat := prior.Request.DCS.Workspace.Seat
			if seat != g.Proof.Current.Seat && peer.Request.DCS.Workspace.Seat == seat {
				peers[i].Sample, peers[i].Writer = prior.Sample, prior.Writer
			}
		}
	}
	d.Previous, d.Standbys = g.Proof.Current, peers
	now := time.Now()
	if !d.valid(id, generation, now) || !controllerContinuity(previous, peers, d.Previous.Seat) {
		return nil, errTakeoverConfig
	}

	// Rebuild the complete client plan using the original local TLS roots and
	// signing identity. Never publish the candidate or acquire the election lock.
	next := &TakeoverConfig{DCS: c.DCS, ExpiresAt: d.ExpiresAt, digests: make(map[string][32]byte)}
	next.DCS.Previous = d.Previous
	fence := c.Controller.Fence
	fence.Previous = d.Previous
	err = next.controller(fd, d, fence, now)
	defer clear(next.Signer)
	if err != nil {
		return nil, errTakeoverConfig
	}
	for name, hash := range next.digests {
		if c.digests[name] != hash {
			return nil, errTakeoverConfig
		}
	}
	next.Controller.WithOwnership = old.owned
	next.Controller.Alert = c.Controller.Alert
	if next.Controller.ValidateEnrollment(next.Signer) != nil || c.Verify() != nil {
		return nil, errTakeoverConfig
	}
	out, err := json.Marshal(d, json.Deterministic(true))
	if err != nil || len(out) > takeoverLimit {
		return nil, errTakeoverConfig
	}
	return out, nil
}

func controllerContinuity(previous, peers []takeoverStandby, winner string) bool {
	elected, survivor := previous[0], previous[1]
	if elected.Request.DCS.Workspace.Seat != winner {
		elected, survivor = survivor, elected
	}
	if elected.Request.DCS.Workspace.Seat != winner {
		return false
	}
	for _, p := range peers {
		q := p.Request
		for _, old := range previous {
			if q.ID == old.Request.ID || q.Epoch <= old.Request.Epoch {
				return false
			}
		}
		if q.DCS.Workspace.Seat == survivor.Request.DCS.Workspace.Seat {
			expected := survivor
			expected.Request.ID, expected.Request.Epoch = q.ID, q.Epoch
			expected.Request.Leader, expected.Request.Target = winner, winner
			if !reflect.DeepEqual(p, expected) {
				return false
			}
			continue
		}
		// The two validated requests already agree on the deployment. The
		// returning seat has its own certificate digest and standby operation.
		if q.DCS.Trust.RequirePostgres != survivor.Request.DCS.Trust.RequirePostgres ||
			!q.DCS.Trust.ExpiresAt.Equal(survivor.Request.DCS.Trust.ExpiresAt) {
			return false
		}
		for _, endpoint := range []takeoverEndpoint{p.Sample, p.Writer} {
			if endpoint.Address == elected.Sample.Address || endpoint.Address == elected.Writer.Address ||
				endpoint.PeerSHA256 == elected.Sample.PeerSHA256 || endpoint.PeerSHA256 == elected.Writer.PeerSHA256 {
				return false
			}
		}
	}
	return true
}
