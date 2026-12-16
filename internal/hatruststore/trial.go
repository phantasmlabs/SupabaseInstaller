package hatruststore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"

	"supabase-manager/internal/contracts"
)

// LocalTrial is single-owner and only for a three-seat, single-host lab.
// Both generations must already be installed in the lab's node directories.
// No files are written and no listener or network connection is opened.
type LocalTrial struct {
	root  string
	seats [3]*trialSeat
}

func NewLocalTrial(root string) *LocalTrial   { return &LocalTrial{root: root} }
func (LocalTrial) Format(w fmt.State, _ rune) { _, _ = w.Write([]byte("[redacted TLS trial]")) }
func (LocalTrial) LogValue() slog.Value       { return slog.StringValue("[redacted TLS trial]") }

// Close releases the parsed key references. PEM buffers are wiped immediately
// after each load, independently of the lifetime of the trial.
func (t *LocalTrial) Close() { *t = LocalTrial{} }

type trialSeat struct {
	phase  ReloadPhase
	digest string
	keys   map[string]tls.Certificate
	pools  map[string]*x509.CertPool
}

func (t *LocalTrial) Reload(ctx context.Context, pair contracts.HATrustRotationRequest, phase ReloadPhase) error {
	seat := &trialSeat{phase: phase, digest: pair.Digest, keys: map[string]tls.Certificate{}, pools: map[string]*x509.CertPool{}}
	err := WithReloadFiles(ctx, t.root, pair, phase, func(files map[string][]byte) error {
		for _, role := range []string{"peer", "server", "gateway", "client", "pg-server"} {
			key, err := tls.X509KeyPair(files[role+".crt"], files[role+".key"])
			if err != nil {
				return errUnavailable
			}
			seat.keys[role] = key
		}
		for _, role := range []string{"peer", "client", "server", "pg"} {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(files[role+"-ca.crt"]) {
				return errUnavailable
			}
			seat.pools[role] = pool
		}
		return nil
	})
	if err != nil {
		return err
	}
	t.seats[pair.Current.Seat[0]-'A'] = seat
	return nil
}

// Verify starts with the original cohort. Every later verification uses
// only the in-memory identities that were actually loaded by Reload.
func (t *LocalTrial) Verify(ctx context.Context, pairs [3]contracts.HATrustRotationRequest, expected [3]ReloadPhase) error {
	for i, q := range pairs {
		if q.Current.Seat != string(rune('A'+i)) || q.Current.ID != pairs[0].Current.ID || q.Next.ID != pairs[0].Next.ID || q.Current.ServerID != pairs[0].Current.ServerID || q.Action != "check" || !q.ValidAt(time.Now()) {
			return errUnavailable
		}
		if t.seats[i] == nil && expected[i] == CurrentOnly {
			if err := t.Reload(ctx, q, CurrentOnly); err != nil {
				return err
			}
		}
		seat := t.seats[i]
		if seat == nil || seat.phase != expected[i] || seat.digest != q.Digest {
			return errUnavailable
		}
	}
	for i, src := range t.seats {
		// The ring visits every seat as client and server, including mixed phases.
		j := (i + 1) % 3
		dst := t.seats[j]
		for _, role := range []string{"peer", "client", "gateway", "pg"} {
			remote, clientRoot, serverRoot, host := "server", "client", "server", "dcs-"
			if role == "peer" {
				remote, clientRoot, serverRoot = "peer", "peer", "peer"
			}
			if role == "pg" {
				remote, serverRoot, host = "pg-server", "pg", "pg-"
			}
			client := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host + string(rune('a'+j)), RootCAs: src.pools[serverRoot]}
			server := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{dst.keys[remote]}, SessionTicketsDisabled: true}
			if role != "pg" {
				client.Certificates = []tls.Certificate{src.keys[role]}
				server.ClientAuth = tls.RequireAndVerifyClientCert
				server.ClientCAs = dst.pools[clientRoot]
			}
			if !trialHandshake(ctx, client, server) {
				return errUnavailable
			}
		}
	}
	return ctx.Err()
}

func trialHandshake(ctx context.Context, client, server *tls.Config) bool {
	left, right := net.Pipe()
	deadline := time.Now().Add(2 * time.Second)
	_ = left.SetDeadline(deadline)
	_ = right.SetDeadline(deadline)
	done := make(chan error, 1)
	go func() {
		c := tls.Server(right, server)
		err := c.HandshakeContext(ctx)
		if err == nil {
			_, err = c.Write([]byte{1})
		}
		right.Close()
		done <- err
	}()
	c := tls.Client(left, client)
	err := c.HandshakeContext(ctx)
	var b [1]byte
	if err == nil {
		_, err = io.ReadFull(c, b[:])
	}
	left.Close()
	serverErr := <-done
	return err == nil && serverErr == nil && b[0] == 1
}
