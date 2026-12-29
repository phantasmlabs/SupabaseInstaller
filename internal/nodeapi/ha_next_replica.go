package nodeapi

import (
	"crypto/sha256"
	"encoding/json/v2"
	"reflect"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/haagentfs"
)

// nextReplicaConfig derives an offline proposal from the local sampler and
// the writer proposal validated by nextWriterConfig. A grant cannot supply
// new controllers, witnesses, certificates, peers or enrollment lifetimes.
func nextReplicaConfig(dir, id string, generation int64, c WriterIngressConfig) ([]byte, error) {
	if c.Handoff != nil || !c.validGrantHistory() {
		return nil, errTakeoverConfig
	}
	old, err := LoadTakeoverConfig(dir, id, generation)
	if err != nil {
		return nil, errTakeoverConfig
	}
	defer clear(old.Signer)
	defer old.replacement.clear()
	if old.Controller != nil || old.Replica == nil || old.DCS.Previous != c.GrantHistory[len(c.GrantHistory)-1].Proof.Previous ||
		old.Replica.Witness.Equal(c.GrantKey) {
		return nil, errTakeoverConfig
	}

	q := old.Replica.Request
	w := q.DCS.Workspace
	if c.Switch.ID == q.ID || c.Switch.Epoch <= q.Epoch || !c.Switch.ValidAt(time.Now()) {
		return nil, errTakeoverConfig
	}
	q.ID, q.Epoch = c.Switch.ID, c.Switch.Epoch
	q.Action, q.Leader, q.Target = "ready", w.Seat, w.Seat
	if !reflect.DeepEqual(q, c.Switch) {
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
	if err != nil || sha256.Sum256(raw) != old.digests["takeover.json"] ||
		json.Unmarshal(raw, &d, json.RejectUnknownMembers(true)) != nil || d.Role != "replica" || d.Replica == nil {
		return nil, errTakeoverConfig
	}
	d.Previous = c.Previous
	q.Action, q.Leader, q.Target = "inspect", d.Previous.Seat, d.Previous.Seat
	d.Replica.Request = q
	if !d.valid(id, generation, time.Now()) || old.Verify() != nil {
		return nil, errTakeoverConfig
	}
	out, err := json.Marshal(d)
	if err != nil || len(out) > takeoverLimit {
		return nil, errTakeoverConfig
	}
	return out, nil
}
