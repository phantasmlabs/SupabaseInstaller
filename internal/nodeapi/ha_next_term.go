package nodeapi

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"supabase-manager/internal/hapgprimary"
)

// PrepareNextTerm only produces installer inputs. The grant bundle supplies
// receiver credentials again at installation, where history is rechecked.
func PrepareNextTerm(writerDir, takeoverDir, root, id, address string, generation int64, raw []byte) ([]byte, error) {
	var op [16]byte
	rand.Read(op[:])
	return prepareTerm(writerDir, takeoverDir, root, id, address, generation, raw, hex.EncodeToString(op[:]), time.Now().UnixNano())
}

func prepareTerm(writerDir, takeoverDir, root, id, address string, generation int64, raw []byte, operation string, epoch int64) ([]byte, error) {
	var g hapgprimary.WriterGrant
	if len(raw) > 16<<10 || json.Unmarshal(raw, &g, json.RejectUnknownMembers(true)) != nil {
		return nil, errTakeover
	}
	s, err := LoadTakeoverService(takeoverDir, root, id, generation)
	if err != nil {
		return nil, errTakeover
	}
	defer s.Close()
	if s.cfg.Controller != nil || s.cfg.Replica == nil || s.cfg.DCS.Previous != g.Proof.Previous || s.CheckLocal(address, writerDir, root) != nil {
		return nil, errTakeover
	}
	c, full, err := nextWriterConfig(writerDir, root, id, generation, g, operation, epoch)
	if err != nil {
		return nil, errTakeover
	}
	doc, err := nextReplicaConfig(takeoverDir, id, generation, c)
	if err != nil || s.cfg.Verify() != nil || !s.followValid() {
		return nil, errTakeover
	}
	// The installer requires absent keys, including a zero-valued numeric
	// grantPort which JSON v2 would retain with omitempty.
	var base map[string]jsontext.Value
	if json.Unmarshal(full, &base) != nil {
		return nil, errTakeover
	}
	for _, field := range []string{"grantKey", "grantPort", "grantClientSHA256"} {
		delete(base, field)
	}
	return json.Marshal(struct {
		Writer   map[string]jsontext.Value `json:"writer"`
		Takeover jsontext.Value            `json:"takeover"`
	}{base, doc})
}

// VerifyNextTerm regenerates the proposed files from the currently installed
// enrollment. No externally supplied key, operation history or endpoint is
// accepted in place of the locally pinned survivor identity.
func VerifyNextTerm(writerDir, takeoverDir, root, id, address string, generation int64, input []byte) error {
	var req struct {
		Handoff  jsontext.Value `json:"handoff"`
		Takeover jsontext.Value `json:"takeover"`
		Writer   jsontext.Value `json:"writer"`
	}
	var d takeoverDocument
	if len(input) > 128<<10 || json.Unmarshal(input, &req, json.RejectUnknownMembers(true)) != nil || json.Unmarshal(req.Takeover, &d, json.RejectUnknownMembers(true)) != nil {
		return errTakeover
	}
	var expected struct {
		Takeover jsontext.Value `json:"takeover"`
		Writer   jsontext.Value `json:"writer"`
	}
	switch d.Role {
	case "controller":
		if req.Writer != nil || d.Replica != nil {
			return errTakeover
		}
		peers, err := json.Marshal(d.Standbys)
		if err != nil {
			return errTakeover
		}
		expected.Takeover, err = PrepareNextController(takeoverDir, id, generation, req.Handoff, peers)
		if err != nil {
			return errTakeover
		}
	case "replica":
		if writerDir == "" || d.Replica == nil {
			return errTakeover
		}
		q := d.Replica.Request
		raw, err := prepareTerm(writerDir, takeoverDir, root, id, address, generation, req.Handoff, q.ID, q.Epoch)
		if err != nil || json.Unmarshal(raw, &expected) != nil {
			return errTakeover
		}
	default:
		return errTakeover
	}
	if !sameProposal(req.Takeover, expected.Takeover) || !sameProposal(req.Writer, expected.Writer) {
		return errTakeover
	}
	return nil
}

// Preserve integer precision even for etcd leases above 2^53.
func sameProposal(a, b jsontext.Value) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	opts := jsontext.ReorderRawObjects(true)
	return a.Format(opts) == nil && b.Format(opts) == nil && bytes.Equal(a, b)
}
