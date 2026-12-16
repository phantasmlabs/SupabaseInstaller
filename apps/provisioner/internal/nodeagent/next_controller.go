package nodeagent

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"os"

	"supabase-manager/internal/nodeapi"
)

// PrepareNextController is only available on the installed controller via
// local exec. The signing key and TLS files never enter the input or output.
func PrepareNextController(in io.Reader, out io.Writer) error {
	dir := os.Getenv("NODE_HA_TAKEOVER_DIR")
	bad := errors.New("next controller enrollment unavailable")
	if os.Getenv("NODE_ACTION") != "prepare-next-controller" || os.Getenv("NODE_RUNTIME") != "enabled" || checkDir(dir) != nil {
		return bad
	}
	st, err := load(os.Getenv("NODE_STATE_DIR"), active)
	if err != nil || st.ID != st.Grant.NodeID {
		return bad
	}
	const limit = 96 << 10
	raw, err := io.ReadAll(io.LimitReader(in, limit+1))
	if err != nil || len(raw) > limit {
		return bad
	}
	var request struct {
		Handoff  jsontext.Value `json:"handoff"`
		Standbys jsontext.Value `json:"standbys"`
	}
	if json.Unmarshal(raw, &request, json.RejectUnknownMembers(true)) != nil {
		return bad
	}
	doc, err := nodeapi.PrepareNextController(dir, st.ID, st.Grant.Generation, request.Handoff, request.Standbys)
	if err != nil {
		return bad
	}
	data, err := json.Marshal(map[string]jsontext.Value{"takeover": doc})
	if err != nil {
		return bad
	}
	_, err = out.Write(append(data, '\n'))
	return err
}

// VerifyNextTerm is a local, read-only preflight before service replacement.
func VerifyNextTerm(in io.Reader) error {
	dir := os.Getenv("NODE_HA_TAKEOVER_DIR")
	bad := errors.New("invalid next term")
	if os.Getenv("NODE_ACTION") != "verify-next-term" || os.Getenv("NODE_RUNTIME") != "enabled" || checkDir(dir) != nil {
		return bad
	}
	st, err := load(os.Getenv("NODE_STATE_DIR"), active)
	if err != nil || st.ID != st.Grant.NodeID {
		return bad
	}
	var writer string
	if os.Getenv("NODE_HA_WRITER_INGRESS") == "1" {
		writer = os.Getenv("NODE_HA_WRITER_DIR")
		if checkDir(writer) != nil {
			return bad
		}
	}
	raw, err := io.ReadAll(io.LimitReader(in, (128<<10)+1))
	if err != nil {
		return bad
	}
	return nodeapi.VerifyNextTerm(writer, dir, os.Getenv("NODE_PROJECT_ROOT"), st.ID, st.Address, st.Grant.Generation, raw)
}
