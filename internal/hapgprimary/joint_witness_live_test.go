//go:build integration

package hapgprimary

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapki"
)

// The subprocess receives a dedicated witness identity and an etcd client
// through an anonymous pipe. It has no Docker socket or PG credentials.
type jointWitnessConfig struct {
	Target              PowerTarget
	SigningKey          ed25519.PrivateKey
	Flush               uint64
	LiveTraffic         bool
	OldPID              int
	Member              string
	Hosts               map[string]string
	Strict              bool
	DCSCA, DCSKey       []byte
	DCSCert             [][]byte
	ClientCA, Cert, Key []byte
	Pin                 [32]byte
	Expires             time.Time
}

func startJointWitness(t *testing.T, o EtcdVacancyObserver, target PowerTarget, key ed25519.PrivateKey, flush uint64, ca []byte) RemoteFencePeer {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile("/tmp/old/postmaster.pid")
	must(err)
	pid, err := strconv.Atoi(strings.SplitN(string(raw), "\n", 2)[0])
	must(err)
	if pid <= 1 || target.Previous != o.Previous || flush == 0 {
		t.Fatal("invalid old primary binding")
	}
	b, err := hapki.Issue(o.Previous.Scope, time.Now())
	must(err)
	defer b.Clear()
	files := b.Members[0].Etcd
	server, err := tls.X509KeyPair(files["server.crt"], files["server.key"])
	must(err)
	client, err := tls.X509KeyPair(b.Probe["client.crt"], b.Probe["client.key"])
	must(err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(b.Probe["server-ca.crt"]) {
		t.Fatal("missing witness CA")
	}
	dcsKey, err := x509.MarshalPKCS8PrivateKey(o.Client.PrivateKey)
	must(err)
	expires := time.Now().Add(time.Minute)
	cfg := jointWitnessConfig{
		Target: target, SigningKey: key, Flush: flush, LiveTraffic: os.Getenv("SBI_LINKED_REALTIME") == "1", OldPID: pid, Member: o.Member, Hosts: o.Hosts, Strict: o.StrictSync,
		DCSCA: ca, DCSKey: dcsKey, DCSCert: o.Client.Certificate,
		ClientCA: files["client-ca.crt"], Cert: files["server.crt"], Key: files["server.key"],
		Pin: sha256.Sum256(client.Certificate[0]), Expires: expires,
	}
	payload, err := json.Marshal(cfg)
	must(err)
	l := writerListener(t)
	address := l.Addr().(*net.TCPAddr).AddrPort()
	fd, err := l.File()
	must(err)
	defer fd.Close()
	exe, err := os.Executable()
	must(err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestJointWitnessDaemon$", "-test.timeout=75s")
	cmd.Env = []string{"HA_JOINT_WITNESS_CHILD=1", "PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
	cmd.Stdin = bytes.NewReader(payload)
	cmd.ExtraFiles = []*os.File{fd}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	must(cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	must(l.Close())
	peer := RemoteFencePeer{Address: address, ServerName: "dcs-a", Roots: roots, Identity: client,
		PeerSHA256: sha256.Sum256(server.Certificate[0]), Previous: o.Previous, ExpiresAt: expires}
	tlsCfg, err := peer.tlsConfig(false)
	must(err)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 4 * time.Second}, "tcp4", address.String(), tlsCfg)
	must(err)
	_ = conn.Close()
	t.Logf("independent mTLS witness pid=%d watching postmaster pid=%d", cmd.Process.Pid, pid)
	return peer
}

// Only the hardware hold is simulated. Recheck the old postmaster and
// compare the last observed flush with offline PG17 WAL on every challenge.
type jointPower struct{ cfg jointWitnessConfig }

func (p jointPower) Inspect(ctx context.Context, target PowerTarget) (PowerState, error) {
	if ctx.Err() != nil || target != p.cfg.Target {
		return PowerState{}, ErrOldWriter
	}
	version, e := os.ReadFile("/tmp/old/PG_VERSION")
	if e != nil || strings.TrimSpace(string(version)) != "17" {
		return PowerState{}, ErrOldWriter
	}
	if _, e = os.Lstat("/tmp/old/postmaster.pid"); !os.IsNotExist(e) {
		return PowerState{}, ErrOldWriter
	}
	// Docker's PID 1 may not reap a detached postmaster immediately.
	raw, e := os.ReadFile("/proc/" + strconv.Itoa(p.cfg.OldPID) + "/stat")
	if !os.IsNotExist(e) && (e != nil || !strings.HasPrefix(string(raw[bytes.LastIndexByte(raw, ')')+1:]), " Z ")) {
		return PowerState{}, ErrOldWriter
	}
	return PowerState{Target: target, Off: true, RestartBlocked: true, VolumeFenced: true, HoldID: "joint-lab-hold"}, nil
}
func (p jointPower) ReadFinalWAL(ctx context.Context, target PowerTarget, hold string) (OfflineFlush, error) {
	state, e := p.Inspect(ctx, target)
	if e != nil || state.HoldID != hold {
		return OfflineFlush{}, ErrOldWriter
	}
	const data = "/tmp/old"
	control, err := exec.CommandContext(ctx, "pg_controldata", data).CombinedOutput()
	if err != nil || bytes.Contains(control, []byte("WARNING")) {
		return OfflineFlush{}, ErrOldWriter
	}
	fields := make(map[string]string)
	for _, line := range strings.Split(string(control), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			fields[k] = strings.TrimSpace(v)
		}
	}
	timeline := strconv.FormatUint(uint64(target.Previous.Timeline), 10)
	if fields["Database system identifier"] != target.Previous.SystemID || fields["Database cluster state"] != "in production" || fields["Latest checkpoint's TimeLineID"] != timeline {
		return OfflineFlush{}, ErrOldWriter
	}
	// Immediate shutdown leaves no clean shutdown checkpoint. pg_waldump
	// must reach the zero tail, not a partial/corrupt record or missing file.
	dump := exec.CommandContext(ctx, "pg_waldump", "-p", data+"/pg_wal", "--timeline="+timeline, "--start="+fields["Latest checkpoint location"])
	var diagnostic bytes.Buffer
	dump.Stderr = &diagnostic
	if err = dump.Run(); err == nil || ctx.Err() != nil {
		return OfflineFlush{}, ErrOldWriter
	}
	tail := shutdownTail.FindStringSubmatch(strings.TrimSpace(diagnostic.String()))
	if tail == nil {
		return OfflineFlush{}, ErrOldWriter
	}
	end, err := parseLSN(tail[2])
	if err != nil || end < p.cfg.Flush || (!p.cfg.LiveTraffic && end != p.cfg.Flush) {
		return OfflineFlush{}, ErrOldWriter
	}
	return OfflineFlush{Target: target, HoldID: hold, Timeline: target.Previous.Timeline, LSN: end}, nil
}

func TestJointWitnessDaemon(t *testing.T) {
	if os.Getenv("HA_JOINT_WITNESS_CHILD") != "1" {
		t.Skip("only inside the joint PostgreSQL experiment")
	}
	var cfg jointWitnessConfig
	if err := json.NewDecoder(os.Stdin).Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(3, "witness")
	l, err := net.FileListener(f)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	defer l.Close()
	key, err := x509.ParsePKCS8PrivateKey(cfg.DCSKey)
	if err != nil {
		t.Fatal(err)
	}
	o := EtcdVacancyObserver{Previous: cfg.Target.Previous, Member: cfg.Member, Hosts: cfg.Hosts, StrictSync: cfg.Strict,
		Roots: x509.NewCertPool(), Client: tls.Certificate{Certificate: cfg.DCSCert, PrivateKey: key}}
	id, err := tls.X509KeyPair(cfg.Cert, cfg.Key)
	if err != nil {
		t.Fatal(err)
	}
	peer := RemoteFencePeer{Previous: o.Previous, Identity: id, Roots: x509.NewCertPool(), PeerSHA256: cfg.Pin,
		Address: l.Addr().(*net.TCPAddr).AddrPort(), ExpiresAt: cfg.Expires}
	if !o.Roots.AppendCertsFromPEM(cfg.DCSCA) || !peer.Roots.AppendCertsFromPEM(cfg.ClientCA) {
		t.Fatal("bad lab trust")
	}
	witness, err := NewPowerWitness(o, cfg.Target, jointPower{cfg}, cfg.SigningKey, func(_ context.Context, fn func() error) error { return fn() })
	if err != nil {
		t.Fatal(err)
	}
	if err := witness.Serve(t.Context(), l.(*net.TCPListener), peer); err != nil {
		t.Fatal(err)
	}
}
