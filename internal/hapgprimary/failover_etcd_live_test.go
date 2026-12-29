//go:build integration

package hapgprimary

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/internal/hapki"
)

func TestEtcdVacancyDocker(t *testing.T)   { runVacancyDocker(t, false) }
func TestJointTakeoverDocker(t *testing.T) { runVacancyDocker(t, true) }

func runVacancyDocker(t *testing.T, joint bool) {
	apk := os.Getenv("HA_ETCD_VACANCY_APK")
	if apk == "" {
		t.Skip("requires cached etcd 3.6.10 APK")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	raw, err := os.ReadFile(apk)
	vacancyMust(t, err)
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != "c2ebed4370960ed7f687d6b7a08dacfd65c69472a0e943cd32793e96115b7650" {
		t.Fatal("wrong APK")
	}
	extract := exec.CommandContext(ctx, "tar", "-xOf", "-", "usr/bin/etcd")
	extract.Stdin = bytes.NewReader(raw)
	etcd, err := extract.Output()
	vacancyMust(t, err)
	binary := filepath.Join(t.TempDir(), "reload.test")
	build := exec.CommandContext(ctx, "go", "test", "-tags=integration", "-c", "-o", binary, ".")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	child, err := os.ReadFile(binary)
	vacancyMust(t, err)
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	for name, data := range map[string][]byte{"etcd": etcd, "reload.test": child} {
		vacancyMust(t, w.WriteHeader(&tar.Header{Name: name, Mode: 0700, Size: int64(len(data))}))
		_, err = w.Write(data)
		vacancyMust(t, err)
	}
	vacancyMust(t, w.Close())
	mode := "vacancy"
	if joint {
		mode = "joint"
	}
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none", "-e", "SBI_VACANCY_MODE="+mode, "--read-only", "--tmpfs", "/tmp:exec,mode=1777", "--add-host", "dcs-b:127.0.0.1", "--user", "postgres", "-i", "--entrypoint", "/bin/sh", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", "cd /tmp; tar xf -; HA_ETCD_VACANCY_CHILD=1 ./reload.test -test.run='^TestEtcdVacancyChild$' -test.timeout=90s -test.v")
	cmd.Stdin = &archive
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	} else {
		t.Log(string(out))
	}
}

func TestEtcdVacancyChild(t *testing.T) {
	if os.Getenv("HA_ETCD_VACANCY_CHILD") != "1" {
		t.Skip("isolated container only")
	}

	root := t.TempDir()
	scope := "sbi-ha-" + strings.Repeat("1", 32)
	b, err := hapki.Issue(scope, time.Now())
	vacancyMust(t, err)
	defer b.Clear()
	dir := root + "/tls/"
	vacancyMust(t, os.Mkdir(dir, 0700))
	for n, v := range b.Members[1].Etcd {
		vacancyMust(t, os.WriteFile(dir+n, v, 0600))
	}
	c, p := "https://127.0.0.1:2379", "https://127.0.0.1:2380"
	if os.Getenv("SBI_LINKED_REALTIME") == "1" && os.Getenv("SBI_JOINT_FAULT") == "partition" {
		c = "https://0.0.0.0:2379" // private Docker network, client certificates still mandatory
	}
	args := []string{"--name=dcs-b", "--data-dir=" + root + "/data", "--initial-cluster=dcs-b=" + p, "--listen-peer-urls=" + p, "--initial-advertise-peer-urls=" + p, "--listen-client-urls=" + c, "--advertise-client-urls=https://dcs-b:2379", "--client-cert-auth=true", "--peer-client-cert-auth=true", "--cert-file=" + dir + "server.crt", "--key-file=" + dir + "server.key", "--trusted-ca-file=" + dir + "client-ca.crt", "--client-cert-file=" + dir + "gateway.crt", "--client-key-file=" + dir + "gateway.key", "--peer-cert-file=" + dir + "peer.crt", "--peer-key-file=" + dir + "peer.key", "--peer-trusted-ca-file=" + dir + "peer-ca.crt"}
	proc := exec.CommandContext(t.Context(), "/tmp/etcd", args...)
	vacancyMust(t, proc.Start())
	defer func() { proc.Process.Kill(); proc.Wait() }()
	pair, err := tls.X509KeyPair(b.Probe["client.crt"], b.Probe["client.key"])
	vacancyMust(t, err)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(b.Probe["server-ca.crt"])
	client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}}}}
	defer client.CloseIdleConnections()
	type response struct {
		ID     int64 `json:"ID,string"`
		Header struct {
			Cluster  uint64 `json:"cluster_id,string"`
			Revision int64  `json:"revision,string"`
		}
	}
	rpc := func(path string, body map[string]any) response {
		data, _ := json.Marshal(body)
		for end := time.Now().Add(8 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			r, e := client.Post("https://dcs-b:2379/v3/"+path, "application/json", bytes.NewReader(data))
			if e != nil {
				if time.Now().After(end) {
					t.Fatal(e)
				}
				continue
			}
			defer r.Body.Close()
			var v response
			if r.StatusCode != 200 || json.NewDecoder(r.Body).Decode(&v) != nil {
				t.Fatal(path, r.StatusCode)
			}
			return v
		}
	}
	ttl := "60"
	if os.Getenv("SBI_LINKED_REALTIME") == "1" {
		ttl = "180"
		if fault := os.Getenv("SBI_JOINT_FAULT"); fault == "crash" || fault == "partition" {
			ttl = "12"
		}
	}
	lease := rpc("lease/grant", map[string]any{"TTL": ttl}).ID
	put := func(k, v string) response {
		m := map[string]any{"key": []byte("/service/" + scope + "/" + k), "value": []byte(v)}
		if k == "leader" {
			m["lease"] = strconv.FormatInt(lease, 10)
		}
		return rpc("kv/put", m)
	}
	del := func() response {
		return rpc("kv/deleterange", map[string]any{"key": []byte("/service/" + scope + "/leader")})
	}
	if os.Getenv("SBI_VACANCY_MODE") == "joint" {
		jointTakeover(t, scope, roots, pair, b.Probe["server-ca.crt"], func(id string) LeaderTerm {
			put("initialize", id)
			put("config", `{"synchronous_mode":true,"synchronous_mode_strict":true,"synchronous_node_count":1}`)
			created := put("leader", "pg-a")
			put("sync", `{"leader":"pg-a","sync_standby":"pg-b","quorum":0}`)
			return LeaderTerm{Scope: scope, Seat: "A", Cluster: created.Header.Cluster, Revision: created.Header.Revision, Lease: lease, Timeline: 1, SystemID: id}
		}, func() { rpc("lease/revoke", map[string]any{"ID": strconv.FormatInt(lease, 10)}) }, &client)
		return
	}
	put("initialize", "123")
	put("config", `{"synchronous_mode":true,"synchronous_mode_strict":true,"synchronous_node_count":1}`)
	created := put("leader", "pg-a")
	put("sync", `{"leader":"pg-a","sync_standby":"pg-b","quorum":0}`)
	f := election(t)
	prev := LeaderTerm{Scope: scope, Seat: "A", Cluster: created.Header.Cluster, Revision: created.Header.Revision, Lease: lease, Timeline: 7, SystemID: "123"}
	f.policy.Previous = prev
	for i := range f.before.Replicas {
		f.before.Replicas[i].Source = prev
	}
	o := EtcdVacancyObserver{Previous: prev, StrictSync: true, Member: "dcs-b", Roots: roots, Client: pair, Sample: func(context.Context) ([2]ReplicaProgress, error) { return f.before.Replicas, nil }}
	if _, e := o.Observe(t.Context()); e == nil {
		t.Fatal("leader still present")
	}
	if absent, err := o.vacant(t.Context()); err != nil || absent {
		t.Fatal("healthy leader reported missing", err)
	}
	// Only B is resolvable in this isolated network. Lose the preferred
	// peer before observing vacancy and competing for the reservation.
	o.Member = "dcs-a"
	put("other", "b")
	deleted := del()
	put("other", "c")
	f.policy.Observe = o.Observe
	d, e := f.policy.Decide(t.Context())
	if e != nil || d.VacancyRevision() != deleted.Header.Revision {
		t.Fatal("vacancy", e, d.VacancyRevision(), deleted.Header.Revision)
	}
	if absent, err := o.vacant(t.Context()); err != nil || !absent {
		t.Fatal("vacancy unavailable", err)
	}
	claim := PromotionClaim{Candidate: d.candidate, DeletedAt: d.vacancy, ReadRevision: d.observed}
	// Two independent clients see the same vacancy. Only one may progress
	// even if the other retries with a fresh DCS revision after restart.
	results := make(chan int64, 2)
	for range 2 {
		go func() { r, _ := o.reserve(t.Context(), claim); results <- r }()
	}
	a, cRev := <-results, <-results
	if min(a, cRev) != 0 || max(a, cRev) != d.observed+1 {
		t.Fatal("reservation", a, cRev)
	}
	claim.ReadRevision = max(a, cRev)
	if _, e = o.reserve(t.Context(), claim); e == nil {
		t.Fatal("same former term reserved twice")
	}
	put("config", `{"pause":true}`)
	if _, e := o.Observe(t.Context()); e == nil {
		t.Fatal("paused")
	}
	put("config", `{"synchronous_mode":true,"synchronous_mode_strict":true,"synchronous_node_count":1}`)
	next := put("leader", "pg-a")
	if _, e := o.vacant(t.Context()); e != ErrReconcilePromotion {
		t.Fatal("different live term", e)
	}
	lost := del()
	if _, e := o.Observe(t.Context()); e == nil {
		t.Fatal("ABA")
	}
	// A distinct term has its own idempotency key. Check that neither
	// maintenance nor a transient post-observation leader permits dispatch.
	o.Previous.Revision = next.Header.Revision
	claim.Candidate.Source = o.Previous
	claim.DeletedAt = lost.Header.Revision
	claim.ReadRevision = put("maintenance", "true").Header.Revision
	if _, e = o.reserve(t.Context(), claim); e == nil {
		t.Fatal("maintenance")
	}
	claim.ReadRevision = rpc("kv/deleterange", map[string]any{"key": []byte("/service/" + scope + "/maintenance")}).Header.Revision
	put("leader", "pg-c")
	del()
	if _, e = o.reserve(t.Context(), claim); e == nil {
		t.Fatal("post-observation ABA")
	}

	// Exercise the distributed controller against real etcd. Standby SQL
	// and promotion are simulated, while reservation and history are live.
	leader := put("leader", "pg-a")
	o.Previous.Revision = leader.Header.Revision
	// Each succession provisions new authenticated peers for the actual
	// preceding live lease, while keeping the same etcd history and scope.
	pub, key, err := ed25519.GenerateKey(nil)
	vacancyMust(t, err)
	// In the fourth term delay the strict replica, let it catch up, then
	// lose volume isolation immediately after the candidate takes the leader key.
	for round, seats := range [][2]string{{"B", "C"}, {"C", "A"}, {"A", "B"}, {"B", "C"}} {
		fault := round == 3
		current := o.Previous
		put("sync", fmt.Sprintf(`{"leader":"pg-%s","sync_standby":"pg-%s","quorum":0}`, strings.ToLower(current.Seat), strings.ToLower(seats[0])))
		requests := requestsForTerm(t, current.Seat, seats)
		f := election(t)
		t.Logf("re-enrolled %s -> %s", current.Seat, seats[0])
		nextTerm := func(o EtcdVacancyObserver) LeaderTerm {
			run, stop := context.WithTimeout(t.Context(), 12*time.Second)
			defer stop()
			own := func(_ context.Context, fn func() error) error { return fn() }
			attempts, alerts, armed := 0, 0, 0
			var caughtUp atomic.Bool
			var promotions atomic.Int32
			controller := DistributedTakeover{DCS: o, Witness: f.policy.Witness, Alert: func(e error) {
				alerts++
				switch {
				case alerts == 1 && FailoverReason(e) == "ownership":
				case fault && alerts == 2 && FailoverReason(e) == "replay_lag" && promotions.Load() == 0:
					caughtUp.Store(true)
				case fault && alerts == 3 && FailoverReason(e) == "isolation_unverified" && errors.Is(e, ErrReconcilePromotion):
				default:
					t.Fatal("unexpected controller alert", alerts, e)
				}
			}, WithOwnership: func(_ context.Context, fn func() error) error {
				attempts++
				if attempts == 1 {
					return ErrCandidate
				} // local ownership not ready at startup
				return fn()
			}, OnArmed: func() {
				armed++
				if alerts != 1 || armed != 1 {
					t.Fatal("unexpected re-arm")
				}
				del() // inject lease loss only after both mTLS pins are established
			}}
			fl, fs, fc, _ := remotePair(t, o.Previous)
			controller.Fence = fc
			target := PowerTarget{Previous: o.Previous, Host: "host-" + current.Seat, Volume: "volume-" + current.Seat}
			hardware := newPowerStub(target, lastFlush)
			witness, e := NewPowerWitness(o, target, hardware, f.private, own)
			vacancyMust(t, e)
			go witness.Serve(run, fl, fs)
			var dirs [2]string
			for i, progress := range f.before.Replicas {
				progress.Source = o.Previous
				progress.Seat, progress.ReplayTimeline = seats[i], o.Previous.Timeline
				progress.Synchronous = false
				l, s, c, _ := remotePair(t, o.Previous)
				controller.Standbys[i] = RemoteReplicaPeer{TLS: c, Request: requests[i]}
				server := RemoteReplicaPeer{TLS: s, Request: requests[i], Witness: f.policy.Witness}
				server.Fence, err = fc.Probe(f.policy.Witness)
				vacancyMust(t, err)
				var promoted LeaderTerm
				ops := replicaOps{
					sample: func(context.Context, bool) (ReplicaProgress, error) {
						r := progress
						if fault && i == 0 && !caughtUp.Load() {
							r.ReplayLSN--
						}
						return r, nil
					},
					promote: func(ctx context.Context, claim PromotionClaim) error {
						if promotions.Add(1) != 1 || i != 0 || !claim.Candidate.Synchronous || promoted.valid() || (fault && !caughtUp.Load()) {
							return ErrCandidate
						}
						tr := o.transport()
						defer tr.CloseIdleConnections()
						if _, e := server.verifyReplicaGrant(ctx, o, claim, progress, func(ops []dcsOp) (int64, []dcsRead, error) { return o.read(ctx, tr, ops) }); e != nil {
							return e
						}
						lease = rpc("lease/grant", map[string]any{"TTL": "60"}).ID
						created := put("leader", "pg-"+strings.ToLower(seats[0]))
						promoted = o.Previous
						promoted.Revision, promoted.Lease, promoted.Seat = created.Header.Revision, lease, seats[0]
						promoted.Timeline++
						if fault {
							witness.mu.Lock()
							hardware.state.VolumeFenced = false
							witness.mu.Unlock()
						}
						return nil
					},
					observe: func(context.Context) (LeaderObservation, error) {
						return LeaderObservation{started: time.Now(), term: promoted, strict: true}, nil
					},
				}
				go server.serve(run, l, own, ops)
				wl, ws, wc, _ := remotePair(t, o.Previous)
				w := requests[i].DCS.Workspace
				receiver := WriterGrantPeer{TLS: ws, Seat: w.Seat, Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: true, Key: pub}
				dirs[i] = t.TempDir()
				vacancyMust(t, os.Chmod(dirs[i], 0700))
				go receiver.Serve(run, wl, dirs[i])
				controller.Writers[i] = receiver
				controller.Writers[i].TLS = wc
			}
			go func() {
				for run.Err() == nil {
					if _, e := os.Stat(filepath.Join(dirs[0], "writer-grant.json")); e == nil {
						stop()
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()
			proof, err := controller.RunResident(run, key)
			if fault {
				witness.mu.Lock()
				expired := witness.expired
				witness.mu.Unlock()
				if !errors.Is(err, ErrReconcilePromotion) || proof != (HandoffEvidence{}) || alerts != 3 || promotions.Load() != 1 || !expired {
					t.Fatal("unsafe post-promotion isolation loss", proof, err, alerts, promotions.Load(), expired)
				}
				for _, dir := range dirs {
					if _, e := os.Stat(filepath.Join(dir, "writer-grant.json")); !os.IsNotExist(e) {
						t.Fatal("writer grant after fence loss", e)
					}
				}
				return LeaderTerm{}
			}
			raw, e := os.ReadFile(filepath.Join(dirs[0], "writer-grant.json"))
			var g WriterGrant
			if err != context.Canceled || e != nil || json.Unmarshal(raw, &g) != nil || g.Verify(pub, time.Now()) != nil || g.Proof != proof || proof.Previous != current || proof.Current.Seat != seats[0] || !g.Strict {
				t.Fatal(err, e, proof)
			}
			if _, e = os.Stat(filepath.Join(dirs[1], "writer-grant.json")); !os.IsNotExist(e) {
				t.Fatal("other seat received authorization")
			}
			return proof.Current
		}(o)
		if _, e := o.vacant(t.Context()); e != ErrReconcilePromotion {
			t.Fatal("old controller did not reject new term", e)
		}
		o.Previous = nextTerm
	}
}
func vacancyMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
