package hapgprimary

import (
	"context"
	"encoding/json"
	"net/netip"

	"supabase-manager/internal/contracts"
)

// WriterPinCheck holds the Agent's immutable workspace, certificate and
// database ownership locks for the entire leadership observation.
type WriterPinCheck func(context.Context, func() error) error

// NewAgentWriterGate only renews an independently trusted local writer. A
// changed lease must be pinned by the operator after fencing the previous
// writer. A client or the Manager cannot supply evidence through this path.
func (r Runner) NewAgentWriterGate(q contracts.HASwitchRequest, previous LeaderTerm, database netip.Addr, check WriterPinCheck) (*WriterGate, error) {
	return r.agentWriterGate(q, previous, database, check, docker)
}

func (r Runner) agentWriterGate(q contracts.HASwitchRequest, previous LeaderTerm, database netip.Addr, check WriterPinCheck, run command) (*WriterGate, error) {
	g, err := r.NewWriterGate(q, previous, nil)
	if err != nil || previous.Seat != q.Leader || !database.Is4() || !database.IsPrivate() || check == nil || !digest.MatchString(r.Image) {
		return nil, ErrWriterIngress
	}
	// A different lease on the very first successful sample is already a
	// replacement, even if the Agent was offline throughout the handoff.
	g.seen = previous
	g.observe = func(ctx context.Context) (LeaderObservation, error) {
		var result LeaderObservation
		err := check(ctx, func() error {
			var err error
			result, err = r.observePinnedLeader(ctx, q, run, database)
			return err
		})
		if err != nil || ctx.Err() != nil {
			return LeaderObservation{}, ErrLeadershipUnknown
		}
		return result, nil
	}
	return g, nil
}

// Use the actual ID just queried for leadership. A changed container IP or
// network cannot silently retarget an existing host-side listener.
func (m member) matchesWriterIP(ctx context.Context, run command, id string, expected netip.Addr) bool {
	raw, err := run(ctx, nil, "container", "inspect", "--format", "{{json .NetworkSettings.Networks}}", id)
	var networks map[string]struct{ NetworkID, IPAddress string }
	if err != nil || len(raw) > 64<<10 || json.Unmarshal(raw, &networks) != nil || len(networks) != 1 {
		return false
	}
	n := networks[m.scope]
	return n.NetworkID != "" && n.NetworkID == m.network && n.IPAddress == expected.String()
}
