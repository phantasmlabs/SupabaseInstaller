package hatruststore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// PostgresRuntime is a trusted local adapter. The caller must own the instance,
// serialize maintenance, and supply a synchronous reload signal (e.g. pg_ctl
// reload) for precisely this postmaster. The callback must not reenter the store.
// Dir/tls must contain private copies, never an immutable installation.
type PostgresRuntime struct {
	Dir      string
	Endpoint netip.AddrPort
	Signal   func(context.Context) error
}

// ErrPostgresUnconfirmed requires operator reconciliation before another seat
// is changed. Never infer the active certificate from a signal receipt alone.
var ErrPostgresUnconfirmed = errors.New("PostgreSQL certificate state unconfirmed")

// ReloadPostgres advances or reverses exactly one stage. It verifies the
// on-disk CA used by new replication clients and the actual SQL server leaf.
// Existing sessions and the separate Patroni HTTPS listener are not reloaded.
func ReloadPostgres(ctx context.Context, root string, pair contracts.HATrustRotationRequest, from, to ReloadPhase, pg PostgresRuntime) error {
	if !adjacentReload(from, to) || pg.Signal == nil || !pg.Endpoint.Addr().IsLoopback() || pg.Endpoint.Port() == 0 {
		return errUnavailable
	}
	pinned := map[string][32]byte{}
	if err := WithReloadFiles(ctx, root, pair, from, func(files map[string][]byte) error {
		for _, n := range contracts.HAPostgresTrustFiles {
			pinned[n] = sha256.Sum256(files[n])
		}
		return nil
	}); err != nil {
		return err
	}
	uncertain := false
	err := WithReloadFiles(ctx, root, pair, to, func(files map[string][]byte) error {
		base, err := haagentfs.OpenRoot(pg.Dir)
		if err != nil {
			return errUnavailable
		}
		defer unix.Close(base)
		dir, err := haagentfs.PrivateDir(base, "tls", false)
		if err != nil {
			return errUnavailable
		}
		defer unix.Close(dir)
		if haagentfs.Lock(ctx, dir) != nil {
			return errUnavailable
		}
		old := map[string][]byte{}
		defer func() {
			for _, v := range old {
				clear(v)
			}
		}()
		for _, n := range contracts.HAPostgresTrustFiles {
			v, err := haagentfs.ReadFile(dir, n, 64<<10)
			old[n] = v
			if err != nil || len(v) == 0 || sha256.Sum256(v) != pinned[n] {
				return errUnavailable
			}
		}
		same := func(f map[string][]byte) bool {
			if !haagentfs.SameDir(base, dir, "tls") {
				return false
			}
			for _, n := range contracts.HAPostgresTrustFiles {
				v, err := haagentfs.ReadFile(dir, n, 64<<10)
				ok := err == nil && bytes.Equal(v, f[n])
				clear(v)
				if !ok {
					return false
				}
			}
			return true
		}
		host := "pg-" + strings.ToLower(pair.Current.Seat)
		if !same(old) || !pg.probe(ctx, host, old) || ctx.Err() != nil {
			return errUnavailable
		}
		changed := []string{}
		uncertain = true
		for _, n := range contracts.HAPostgresTrustFiles {
			if bytes.Equal(old[n], files[n]) {
				continue
			}
			if !haagentfs.SameDir(base, dir, "tls") || !replacePGFile(dir, n, old[n], files[n]) {
				break
			}
			changed = append(changed, n)
		}
		if same(files) && unix.Fsync(dir) == nil && pg.confirm(ctx, host, files) && same(files) && ctx.Err() == nil {
			return nil
		}
		// Cancellation or lost acknowledgement can happen after SIGHUP. Always
		// attempt a bounded compensating reload, even if the request is gone.
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for _, n := range changed {
			if !haagentfs.SameDir(base, dir, "tls") || !replacePGFile(dir, n, files[n], old[n]) {
				return errUnavailable
			}
		}
		uncertain = !(same(old) && unix.Fsync(dir) == nil && pg.confirm(rollback, host, old) && same(old))
		return errUnavailable
	})
	if err != nil && uncertain {
		return ErrPostgresUnconfirmed
	}
	return err
}

func replacePGFile(dir int, name string, expected, data []byte) bool {
	previous, err := haagentfs.ReadFile(dir, name, 64<<10)
	defer clear(previous)
	if err != nil || !bytes.Equal(previous, expected) {
		return false
	}
	tmp := ".tls-" + rand.Text()
	if haagentfs.WriteNew(dir, tmp, data) != nil {
		return false
	}
	if unix.Renameat(dir, tmp, dir, name) != nil {
		_ = unix.Unlinkat(dir, tmp, 0)
		return false
	}
	return true
}

func (pg PostgresRuntime) confirm(ctx context.Context, host string, files map[string][]byte) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if ctx.Err() != nil || pg.Signal(ctx) != nil {
		return false
	}
	for {
		if pg.probe(ctx, host, files) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (pg PostgresRuntime) probe(ctx context.Context, host string, files map[string][]byte) bool {
	pool := x509.NewCertPool()
	leaf, _ := pem.Decode(files["pg-server.crt"])
	if leaf == nil || leaf.Type != "CERTIFICATE" || !pool.AppendCertsFromPEM(files["pg-ca.crt"]) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	c, err := new(net.Dialer).DialContext(ctx, "tcp", pg.Endpoint.String())
	if err != nil {
		return false
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	if c.SetDeadline(deadline) != nil {
		return false
	}
	// PostgreSQL SSLRequest, followed by a single 'S' byte before TLS.
	if _, err = c.Write([]byte{0, 0, 0, 8, 4, 210, 22, 47}); err != nil {
		return false
	}
	var b [1]byte
	if _, err = io.ReadFull(c, b[:]); err != nil || b[0] != 'S' {
		return false
	}
	conn := tls.Client(c, &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: pool})
	return conn.HandshakeContext(ctx) == nil && bytes.Equal(conn.ConnectionState().PeerCertificates[0].Raw, leaf.Bytes)
}

// ReloadStep is idempotent for a lost reply. Both initial execution and a
// retry require the target files and a live handshake with the expected leaf.
// The caller serializes maintenance for the entire step.
func (s PostgresSeat) ReloadStep(ctx context.Context, from, to ReloadPhase) error {
	if !adjacentReload(from, to) || s.Runtime.Signal == nil || !s.Runtime.Endpoint.Addr().IsLoopback() || s.Runtime.Endpoint.Port() == 0 {
		return errUnavailable
	}
	if s.matches(ctx, to) {
		return nil
	}
	if err := ReloadPostgres(ctx, s.Root, s.Pair, from, to, s.Runtime); err != nil {
		return err
	}
	if !s.matches(ctx, to) {
		return ErrPostgresUnconfirmed
	}
	return nil
}

func adjacentReload(from, to ReloadPhase) bool {
	phases := []ReloadPhase{CurrentOnly, CurrentOverlap, NextOverlap, NextOnly}
	i, j := slices.Index(phases, from), slices.Index(phases, to)
	return i >= 0 && j >= 0 && (i-j == 1 || j-i == 1)
}
