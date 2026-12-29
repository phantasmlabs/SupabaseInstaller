package haapps

import (
	"slices"
	"strings"
	"testing"
)

func TestProjectIdentityAcrossServices(t *testing.T) {
	q := request(t)
	q.Auth, q.AuthPool = 2, 5
	r := Runner{Root: t.TempDir()}
	pin := projectIdentity(q)
	q.DCS.Workspace.Seat = "B"
	if projectIdentity(q) != pin {
		t.Fatal("seat changes signing identity")
	}
	for _, svc := range []string{"rest", "functions", "auth"} {
		for i := 1; i <= 2; i++ {
			_, args := r.member(q, svc, i).create(q)
			if !slices.Contains(args, identityLabel+"="+pin) || strings.Contains(strings.Join(args, " "), q.JWTSecret) {
				t.Fatal(svc, i)
			}
		}
	}
	q.DCS.Workspace.ManifestSHA256 = strings.Repeat("1", 64)
	if projectIdentity(q) == pin {
		t.Fatal("manifest ignored")
	}
	q = request(t)
	q.JWTSecret = q.Password
	labels := map[string]string{identityLabel: pin}
	start := newReplicaIdentity(q)
	if start.accept(labels) || start.accept(nil) || !start.accept(map[string]string{identityLabel: projectIdentity(q)}) {
		t.Fatal("accepted mismatched start or rejected valid pin")
	}
	q.Action, q.JWTSecret, q.Password = "check", "", ""
	check := newReplicaIdentity(q)
	if !check.accept(labels) || !check.accept(labels) || check.accept(nil) || check.accept(map[string]string{identityLabel: strings.Repeat("1", 64)}) {
		t.Fatal("mixed signing identities")
	}
	legacy := newReplicaIdentity(q)
	if legacy.accept(map[string]string{identityLabel: ""}) || !legacy.accept(nil) || !legacy.accept(nil) || legacy.accept(labels) {
		t.Fatal("legacy identity check")
	}
}
