package hapki

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"
)

func postgresFixture(t *testing.T) [3]map[string][]byte {
	t.Helper()
	files, err := IssuePostgres(testScope, issuedAt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, m := range files {
			clear(m["pg-server.key"])
		}
	})
	return files
}

func TestPostgresTLS(t *testing.T) {
	members := postgresFixture(t)
	other := postgresFixture(t)
	dcs := issueFixture(t, testScope)
	clock := func() time.Time { return issuedAt }
	for i, member := range members {
		seat := string(rune('A' + i))
		if err := VerifyPostgres(testScope, seat, member, ExpiresAt(issuedAt), issuedAt); err != nil {
			t.Fatalf("seat %s: %v", seat, err)
		}
		for _, name := range []string{"pg-server.key", "pg-server.crt"} {
			if bytes.Equal(member[name], members[(i+1)%3][name]) {
				t.Fatal("different seats shared a server identity")
			}
		}
		host := "pg-" + strings.ToLower(seat)
		server := &tls.Config{Time: clock, MinVersion: tls.VersionTLS12, SessionTicketsDisabled: true,
			Certificates: []tls.Certificate{keyPair(t, member, "pg-server")}}
		client := &tls.Config{Time: clock, MinVersion: tls.VersionTLS12, ServerName: host}
		for _, from := range members {
			client.RootCAs = rootsFor(t, from["pg-ca.crt"])
			if err := exchange(t, client, server); err != nil {
				t.Fatalf("TLS to %s: %v", host, err)
			}
		}
		for _, alias := range []string{"writer-a", "writer-b", "writer-c"} {
			client.ServerName = alias
			if err := exchange(t, client, server); err != nil {
				t.Fatalf("TLS to %s via %s: %v", host, alias, err)
			}
		}
		// On an unbuffered pipe TLS 1.3 can block on simultaneous writes
		// when the client rejects the certificate before ServerFinished.
		client.MaxVersion = tls.VersionTLS12
		client.ServerName = "pg-" + string(rune('a'+(i+1)%3))
		var wrongHost x509.HostnameError
		if err := exchange(t, client, server); !errors.As(err, &wrongHost) {
			t.Fatalf("expected name mismatch, got %v", err)
		}
		client.ServerName = host
		for _, root := range [][]byte{dcs.Probe["server-ca.crt"], other[i]["pg-ca.crt"]} {
			client.RootCAs = rootsFor(t, root)
			var untrusted x509.UnknownAuthorityError
			if err := exchange(t, client, server); !errors.As(err, &untrusted) {
				t.Fatalf("expected untrusted PostgreSQL server, got %v", err)
			}
		}
	}
}

func TestPostgresRejectsInvalidIdentity(t *testing.T) {
	if _, err := IssuePostgres("invalid", issuedAt); err == nil {
		t.Fatal("invalid scope accepted")
	}
	if _, err := IssuePostgres(testScope, time.Time{}); err == nil {
		t.Fatal("zero time accepted")
	}
	members := postgresFixture(t)
	a := members[0]
	expires := ExpiresAt(issuedAt)
	if VerifyPostgres(testScope, "B", a, expires, issuedAt) == nil ||
		VerifyPostgres("sbi-ha-"+strings.Repeat("b", 32), "A", a, expires, issuedAt) == nil ||
		VerifyPostgres(testScope, "A", a, expires.Add(time.Second), issuedAt) == nil ||
		VerifyPostgres(testScope, "A", a, expires, expires) == nil ||
		VerifyPostgres(testScope, "A", a, expires, expires.Add(-24*time.Hour-time.Second)) == nil {
		t.Fatal("accepted a different seat, scope or validity window")
	}
	for _, name := range []string{"pg-ca.crt", "pg-server.crt", "pg-server.key"} {
		files := maps.Clone(a)
		delete(files, name)
		if VerifyPostgres(testScope, "A", files, expires, issuedAt) == nil {
			t.Fatalf("accepted missing %s", name)
		}
		files[name] = bytes.Repeat(a[name], 2)
		if VerifyPostgres(testScope, "A", files, expires, issuedAt) == nil {
			t.Fatalf("accepted extra PEM data in %s", name)
		}
	}
	other := postgresFixture(t)
	dcs := issueFixture(t, testScope)
	for name, data := range map[string][]byte{
		"pg-ca.crt":     other[0]["pg-ca.crt"],
		"pg-server.crt": dcs.Members[0].Patroni["client.crt"],
		"pg-server.key": members[1]["pg-server.key"],
		"pg-ca.key":     []byte("unexpected file"),
	} {
		files := maps.Clone(a)
		files[name] = data
		if VerifyPostgres(testScope, "A", files, expires, issuedAt) == nil {
			t.Fatalf("accepted substituted %s", name)
		}
	}
	clear(a["pg-ca.crt"])
	if VerifyPostgres(testScope, "B", members[1], expires, issuedAt) != nil {
		t.Fatal("clearing one seat changed another seat's root")
	}
}
