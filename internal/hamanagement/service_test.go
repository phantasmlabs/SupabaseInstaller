package hamanagement

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/nodeidentity"
)

func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}

func put(t *testing.T, dir, name string, b []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (string, document, *http.Transport) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	prev := hapgprimary.LeaderTerm{Scope: "sbi-ha-" + strings.Repeat("a", 32), SystemID: "101", Seat: "C", Cluster: 1<<63 + 22, Revision: 52, Lease: -3, Timeline: 6}
	certs, e := hapki.Issue(prev.Scope, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(certs.Clear)
	pair, e := tls.X509KeyPair(certs.Probe["client.crt"], certs.Probe["client.key"])
	if e != nil {
		t.Fatal(e)
	}
	files := certs.Members[0].Etcd
	for _, n := range []string{"server.crt", "server.key", "client-ca.crt"} {
		put(t, dir, "management-"+n, files[n])
	}
	d := document{
		Address: "127.0.0.1:4123", Target: hapgprimary.PowerTarget{Previous: prev, Host: "node-c", Volume: "pg-c"},
		ClientSHA256: nodeidentity.Fingerprint(pair.Certificate[0]), ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	put(t, dir, "management.json", encode(t, d))
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certs.Probe["server-ca.crt"])
	server, e := tls.X509KeyPair(files["server.crt"], files["server.key"])
	if e != nil {
		t.Fatal(e)
	}
	pin := sha256.Sum256(server.Certificate[0])
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{pair}, ServerName: "dcs-a", VerifyConnection: func(cs tls.ConnectionState) error {
		if len(cs.VerifiedChains) == 0 || sha256.Sum256(cs.PeerCertificates[0].Raw) != pin {
			return invalid
		}
		return nil
	}}
	return dir, d, &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 4096}
}

func TestStrictEnrollment(t *testing.T) {
	dir, d, _ := fixture(t)
	c, e := credentials(dir)
	if e != nil {
		t.Fatal(e)
	}
	for _, mutate := range []func(*document){
		func(b *document) { b.Address = "0.0.0.0:2345" },
		func(b *document) { b.ClientSHA256 = strings.Repeat("0", 64) },
		func(b *document) { b.Target.Previous.Timeline = 0 },
		func(b *document) { b.Target.Volume = "" }, func(b *document) { b.ExpiresAt = time.Now() },
	} {
		b := d
		mutate(&b)
		put(t, dir, "management.json", encode(t, b))
		if _, e := credentials(dir); e == nil || c.verify() == nil {
			t.Fatal("invalid enrollment")
		}
	}
	put(t, dir, "management.json", encode(t, d))
	if err := c.verify(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "management-server.key"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, e := credentials(dir); e == nil || c.verify() == nil {
		t.Fatal("public key file")
	}
	if _, e := deviceDigest(filepath.Join(dir, "management.json")); e == nil {
		t.Fatal("unprotected adapter")
	}
}

func TestManagementWire(t *testing.T) {
	dir, d, tr := fixture(t)
	c, e := credentials(dir)
	if e != nil {
		t.Fatal(e)
	}
	t.Setenv("NOTIFY_SOCKET", "")
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	power := query{Nonce: rand.Text(), Target: d.Target}
	wal := query{Nonce: rand.Text(), Target: d.Target, HoldID: "lock"}
	state := reply[hapgprimary.PowerState]{power.Nonce, hapgprimary.PowerState{Target: d.Target, HoldID: "lock", Off: true, RestartBlocked: true, VolumeFenced: true}}
	pos := reply[hapgprimary.OfflineFlush]{wal.Nonce, hapgprimary.OfflineFlush{Target: d.Target, HoldID: "lock", Timeline: 6, LSN: 1<<63 + 5}}
	path := filepath.Join(t.TempDir(), "adapter")
	script := "#!/bin/sh\nset -eu\nread -r data || :\ncase \"$1\" in\n" +
		"power-state) echo '" + string(encode(t, state)) + "' ;;\n" +
		"final-wal) echo '" + string(encode(t, pos)) + "' ;;\n*) exit 1;; esac\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	run := func(ctx context.Context, op string, raw []byte) ([]byte, error) {
		calls.Add(1)
		return invoke(ctx, path, op, raw)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.serve(ctx, l, run) }()
	defer func() {
		cancel()
		if e := <-done; e != nil {
			t.Error(e)
		}
	}()
	post := func(op string, q query, status int, expected any) {
		t.Helper()
		body := encode(t, q)
		req, e := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+l.Addr().String()+"/internal/v1/ha/"+op, bytes.NewReader(body))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cache-Control", "no-store")
		res, e := tr.RoundTrip(req)
		if status == 0 {
			if e == nil {
				res.Body.Close()
				t.Fatal("TLS peer accepted")
			}
			return
		}
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		raw, e := io.ReadAll(res.Body)
		if e != nil || res.StatusCode != status || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatal(res.Status, e)
		}
		if expected != nil && !bytes.Equal(bytes.TrimSpace(raw), encode(t, expected)) {
			t.Fatal("bad response")
		}
	}
	post("power-state", power, 200, state)
	post("final-wal", wal, 200, pos)
	bad := wal
	bad.Nonce = rand.Text()
	post("final-wal", bad, 503, nil)
	bad = wal
	bad.HoldID = "other"
	post("final-wal", bad, 503, nil)
	bad.Target.Previous.Revision++
	post("final-wal", bad, 400, nil)
	post("power-state", wal, 400, nil)
	post("final-wal", power, 400, nil)
	post("other", power, 404, nil)
	if calls.Load() != 4 {
		t.Fatal("unexpected device query", calls.Load())
	}
	tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	tr.TLSClientConfig.Certificates = nil
	post("power-state", power, 0, nil)
}

func TestWrongClientPin(t *testing.T) {
	dir, d, tr := fixture(t)
	d.ClientSHA256 = strings.Repeat("1", 64)
	put(t, dir, "management.json", encode(t, d))
	c, e := credentials(dir)
	if e != nil {
		t.Fatal(e)
	}
	leaf, e := x509.ParseCertificate(tr.TLSClientConfig.Certificates[0].Certificate[0])
	if e != nil {
		t.Fatal(e)
	}
	if c.tls.VerifyConnection(tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}, PeerCertificates: []*x509.Certificate{leaf}}) == nil {
		t.Fatal("wrong peer accepted")
	}
}

func TestDeviceOutputBounded(t *testing.T) {
	for _, script := range []string{"exit 1", "head -c 16385 /dev/zero", "sleep 10"} {
		path := filepath.Join(t.TempDir(), "device")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		_, e := invoke(ctx, path, "power-state", nil)
		cancel()
		if !errors.Is(e, invalid) {
			t.Fatal(script, e)
		}
	}
}
