package nodeapi

import (
	"context"
	"net/netip"
	"os/exec"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hatruststore"
)

// The host administrator owns these fixed units and endpoints. No path,
// signal, PID, unit name or command can be supplied in the Manager RPC.
type voterPin struct {
	Seat    string         `json:"seat"`
	Address netip.AddrPort `json:"address"`
	ID      uint64         `json:"id,string"`
}

type jointReload struct {
	Voters   []voterPin     `json:"voters"`
	Client   netip.AddrPort `json:"client"`
	Peer     netip.AddrPort `json:"peer"`
	Patroni  netip.AddrPort `json:"patroni"`
	Cluster  uint64         `json:"cluster,string"`
	Member   uint64         `json:"member,string"`
	SystemID string         `json:"systemId"`
	Role     string         `json:"role"`
}

func (j jointReload) valid(sql netip.AddrPort) bool {
	seen := map[netip.AddrPort]bool{}
	for _, p := range []netip.AddrPort{sql, j.Client, j.Peer, j.Patroni} {
		if !p.Addr().IsLoopback() || p.Addr().Zone() != "" || p.Port() == 0 || seen[p] {
			return false
		}
		seen[p] = true
	}
	return j.Cluster != 0 && j.Member != 0 && contracts.ValidPGSystemID(j.SystemID) && (j.Role == "primary" || j.Role == "replica")
}

func (j jointReload) apply(ctx context.Context, seat hatruststore.PostgresSeat, q PostgresReloadRequest, valid func() bool) error {
	if !j.valid(seat.Runtime.Endpoint) || !valid() {
		return errReloadPin
	}
	probe, err := j.probe(ctx, seat, q)
	if err != nil {
		return errReloadPin
	}
	instance := q.Pair.Current.Scope + "-" + q.Pair.Current.Seat + ".service"
	unit := func(action, kind string) func(context.Context) error {
		return func(c context.Context) error {
			if !valid() {
				return errReloadPin
			}
			return exec.CommandContext(c, "/usr/bin/systemctl", "--user", action, "supabase-ha-"+kind+"@"+instance).Run()
		}
	}
	dcs := hatruststore.EtcdRuntime{Dir: seat.Runtime.Dir, Client: j.Client, Peer: j.Peer, Cluster: j.Cluster, Member: j.Member,
		PeersReady: probe, Stop: unit("stop", "etcd"), Start: unit("start", "etcd")}
	patroni := hatruststore.PatroniRuntime{Endpoint: j.Patroni, SystemID: j.SystemID, Role: j.Role, Signal: unit("reload", "patroni")}
	if err := hatruststore.ReloadEtcd(ctx, seat.Root, q.Pair, q.From, q.To, dcs); err != nil {
		return err
	}
	// Never acknowledge a partial seat. Replaying a pinned step re-probes the
	// live etcd identity even if its files have already changed.
	if patroni.ReloadPatroni(ctx, seat, q.From, q.To) != nil ||
		hatruststore.ReloadClients(ctx, seat.Root, seat.Runtime.Dir, q.Pair, q.From, q.To, unit("restart", "refresh-clients")) != nil ||
		unit("restart", "verify-ingress")(ctx) != nil {
		return hatruststore.ErrPostgresUnconfirmed
	}
	return nil
}
