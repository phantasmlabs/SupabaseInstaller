package hapgprimary

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// EtcdVacancyObserver is configured locally. Sample must independently check
// maintenance, replica identity, readiness and storage. Every failure closes
// the election gate. Historical reads never modify Patroni's leader key.
type EtcdVacancyObserver struct {
	Previous   LeaderTerm
	StrictSync bool
	Member     string
	Hosts      map[string]string // optional fixed addresses; TLS still verifies the DCS member name
	Roots      *x509.CertPool
	Client     tls.Certificate
	Sample     func(context.Context) ([2]ReplicaProgress, error)
}

type dcsRange struct {
	Key      []byte `json:"key"`
	Revision int64  `json:"revision,string,omitempty"`
}
type dcsOp struct {
	Range dcsRange `json:"request_range"`
}
type dcsKV struct {
	Key, Value []byte
	Created    int64 `json:"create_revision,string"`
	Modified   int64 `json:"mod_revision,string"`
	Lease      int64 `json:"lease,string"`
}
type dcsRead struct {
	Count int `json:"count,string"`
	More  bool
	KVs   []dcsKV
}
type dcsReply struct {
	Header struct {
		Cluster  uint64 `json:"cluster_id,string"`
		Revision int64  `json:"revision,string"`
	}
	Succeeded bool
	Responses []struct {
		Range *dcsRead  `json:"response_range"`
		Put   *struct{} `json:"response_put"`
	}
}

var dcsScope = regexp.MustCompile("^sbi-ha-[a-f0-9]{32}$")

func (o EtcdVacancyObserver) valid() bool {
	return o.Previous.valid() && dcsScope.MatchString(o.Previous.Scope) && o.Roots != nil && len(o.Client.Certificate) > 0 && (o.Member == "dcs-a" || o.Member == "dcs-b" || o.Member == "dcs-c")
}

var errDCSUnavailable = errors.New("DCS member unavailable")

func (o EtcdVacancyObserver) transaction(ctx context.Context, tr *dcsTransport, txn any) (dcsReply, error) {
	var empty dcsReply
	raw, err := json.Marshal(txn)
	if err != nil {
		return empty, ErrLeadershipUnknown
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+o.Member+":2379/v3/kv/txn", bytes.NewReader(raw))
	if err != nil {
		return empty, ErrLeadershipUnknown
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return empty, errDCSUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return empty, errDCSUnavailable
	}
	if resp.StatusCode != 200 {
		return empty, ErrLeadershipUnknown
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var v dcsReply
	if err != nil || len(b) >= 1<<20 || json.Unmarshal(b, &v) != nil || !v.Succeeded || v.Header.Cluster != o.Previous.Cluster || v.Header.Revision < o.Previous.Revision {
		return empty, ErrLeadershipUnknown
	}
	return v, nil
}

// Each scan owns its transport. Stick to the last responsive peer for
// historical batches so a dead endpoint consumes only one timeout per scan.
type dcsTransport struct {
	*http.Transport
	preferred string
}

func (o EtcdVacancyObserver) transport() *dcsTransport {
	tr := &dcsTransport{preferred: o.Member, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: o.Roots, Certificates: []tls.Certificate{o.Client}}}}
	if o.Hosts != nil {
		tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, e := net.SplitHostPort(address)
			ip, err := netip.ParseAddr(o.Hosts[host])
			if e != nil || err != nil || port != "2379" || !ip.Is4() || !ip.IsPrivate() {
				return nil, ErrLeadershipUnknown
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
		}
	}
	return tr
}

func (o EtcdVacancyObserver) read(ctx context.Context, tr *dcsTransport, ops []dcsOp) (int64, []dcsRead, error) {
	v, _, err := o.rangeAt(ctx, tr, ops)
	if err != nil || len(v.Responses) != len(ops) {
		return 0, nil, ErrLeadershipUnknown
	}
	out := make([]dcsRead, len(ops))
	for i, r := range v.Responses {
		if r.Range == nil || r.Range.More || r.Range.Count != len(r.Range.KVs) || r.Range.Count > 1 || r.Range.Count == 1 && !bytes.Equal(r.Range.KVs[0].Key, ops[i].Range.Key) {
			return 0, nil, ErrLeadershipUnknown
		}
		out[i] = *r.Range
	}
	return v.Header.Revision, out, nil
}

func (o EtcdVacancyObserver) Observe(ctx context.Context) (Vacancy, error) {
	if !o.valid() || o.Sample == nil {
		return Vacancy{}, ErrLeadershipUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	tr := o.transport()
	defer tr.CloseIdleConnections()
	return o.observe(ctx, func(ops []dcsOp) (int64, []dcsRead, error) { return o.read(ctx, tr, ops) })
}

// Inspect the uninterrupted vacancy and verify the original lease preceding it.
// A leader acquired and removed between reads invalidates this vacancy.
// Missing vacancy history requires independent reconciliation.
func (o EtcdVacancyObserver) observe(ctx context.Context, read func([]dcsOp) (int64, []dcsRead, error)) (Vacancy, error) {
	p := o.Previous
	var empty Vacancy
	prefix := "/service/" + p.Scope + "/"
	current := []dcsOp{}
	for _, suffix := range []string{"leader", "initialize", "config", "failover", "maintenance"} {
		current = append(current, dcsOp{dcsRange{Key: []byte(prefix + suffix)}})
	}
	snapshot := func() (int64, error) {
		rev, r, err := read(current)
		if err != nil || len(r) != 5 || r[0].Count != 0 || r[1].Count != 1 || string(r[1].KVs[0].Value) != p.SystemID || r[2].Count != 1 || r[3].Count != 0 || r[4].Count != 0 {
			return 0, ErrLeadershipUnknown
		}
		var cfg map[string]any
		if json.Unmarshal(r[2].KVs[0].Value, &cfg) != nil || cfg == nil {
			return 0, ErrLeadershipUnknown
		}
		if pause, ok := cfg["pause"]; ok && pause != false {
			return 0, ErrLeadershipUnknown
		}
		if o.StrictSync && (cfg["synchronous_mode"] != true || cfg["synchronous_mode_strict"] != true || cfg["synchronous_node_count"] != float64(1)) {
			return 0, ErrLeadershipUnknown
		}
		return rev, nil
	}
	replicas, err := o.Sample(ctx)
	if err != nil || ctx.Err() != nil {
		return empty, failoverFailure{"replica_sample", ErrLeadershipUnknown}
	}
	end, err := snapshot()
	if err != nil || end <= p.Revision {
		return empty, ErrLeadershipUnknown
	}
	// A long-lived leader can predate compaction. An unchanged key
	// (mod_revision == create_revision) proves the original lease held
	// continuously up to this anchor. Never skip any subsequent revision.
	start := p.Revision
	if end-start > 4096 {
		start = 0
		for distance := int64(1); distance <= 4096; distance *= 2 {
			at := end - distance
			rev, rows, e := read([]dcsOp{{dcsRange{Key: current[0].Range.Key, Revision: at}}})
			if e != nil || rev < end || len(rows) != 1 || ctx.Err() != nil {
				return empty, ErrLeadershipUnknown
			}
			if rows[0].Count == 0 {
				continue
			}
			if len(rows[0].KVs) != 1 || rows[0].KVs[0].Modified != p.Revision || rows[0].KVs[0].Created != p.Revision {
				return empty, ErrLeadershipUnknown
			}
			start = at
			break
		}
		if start == 0 {
			return empty, ErrLeadershipUnknown
		}
	}
	var deleted int64
	for pos := start; pos <= end; {
		batch := make([]dcsOp, 0, 96)
		for len(batch) < 96 && pos <= end {
			batch = append(batch, dcsOp{dcsRange{Key: current[0].Range.Key, Revision: pos}})
			if pos == 1<<63-1 {
				return empty, ErrLeadershipUnknown
			}
			pos++
		}
		rev, rows, err := read(batch)
		if err != nil || rev < end || len(rows) != len(batch) || ctx.Err() != nil {
			return empty, ErrLeadershipUnknown
		}
		for i, r := range rows {
			at := batch[i].Range.Revision
			if r.Count == 0 {
				if at == start {
					return empty, ErrLeadershipUnknown
				}
				if deleted == 0 {
					deleted = at
				}
				continue
			}
			kv := r.KVs[0]
			if deleted != 0 || kv.Created != p.Revision || kv.Lease != p.Lease || string(kv.Value) != "pg-"+strings.ToLower(p.Seat) {
				return empty, ErrLeadershipUnknown
			}
		}
	}
	if deleted == 0 {
		return empty, ErrLeadershipUnknown
	}
	// Bind strict eligibility to Patroni's last synchronous assignment
	// while the exact prior leader still held its lease. Never infer it
	// from a receiver's small lag or a caller-supplied progress flag.
	if o.StrictSync {
		rev, rows, e := read([]dcsOp{{dcsRange{Key: []byte(prefix + "sync"), Revision: deleted - 1}}})
		if e != nil || rev != end || len(rows) != 1 || rows[0].Count != 1 || len(rows[0].KVs) != 1 {
			return empty, failoverFailure{"sync_unverified", ErrLeadershipUnknown}
		}
		var sync struct {
			Leader  string
			Standby string `json:"sync_standby"`
			Quorum  int
		}
		kv := rows[0].KVs[0]
		if kv.Modified < p.Revision || kv.Modified >= deleted || json.Unmarshal(kv.Value, &sync) != nil || sync.Leader != "pg-"+strings.ToLower(p.Seat) || sync.Quorum != 0 {
			return empty, failoverFailure{"sync_unverified", ErrLeadershipUnknown}
		}
		designated := false
		for i, r := range replicas {
			replicas[i].Synchronous = r.Seat != "" && "pg-"+strings.ToLower(r.Seat) == sync.Standby
			designated = designated || replicas[i].Synchronous
		}
		if !designated {
			return empty, failoverFailure{"sync_unverified", ErrCandidate}
		}
	}
	// Reject any writes during the scan rather than miss an intervening leader.
	if last, e := snapshot(); e != nil || last != end || ctx.Err() != nil {
		return empty, ErrLeadershipUnknown
	}
	return Vacancy{Previous: p, DeletedAt: deleted, ReadRevision: end, ElectionAllowed: true, Replicas: replicas}, nil
}

// Retry only side-effect-free reads on the fixed mTLS peer set. A malformed
// reply or foreign cluster is terminal. Never replay an ambiguous reservation.
func (o EtcdVacancyObserver) rangeAt(ctx context.Context, tr *dcsTransport, ops []dcsOp) (dcsReply, string, error) {
	if !o.valid() || len(ops) == 0 {
		return dcsReply{}, "", ErrLeadershipUnknown
	}
	for i, peer := range []string{tr.preferred, "dcs-a", "dcs-b", "dcs-c"} {
		if ctx.Err() != nil {
			break
		}
		if i > 0 && peer == tr.preferred {
			continue
		}
		next := o
		next.Member = peer
		attempt, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
		v, err := next.transaction(attempt, tr, struct {
			Success []dcsOp `json:"success"`
		}{ops})
		cancel()
		if err == nil {
			tr.preferred = peer
			return v, peer, nil
		}
		if err != errDCSUnavailable {
			break
		}
	}
	return dcsReply{}, "", ErrLeadershipUnknown
}
