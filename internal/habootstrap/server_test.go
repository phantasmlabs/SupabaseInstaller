package habootstrap

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

func serverFixture(t *testing.T, a contracts.HAAllocation) contracts.HAServer {
	t.Helper()
	s, err := NewServer(a, "bee-1", a.CreatedAt.Add(24*time.Hour+123456789*time.Nanosecond))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestServerManifestMatchesEachSeatAfterLeaseExpiry(t *testing.T) {
	f := fixture(t, "async")
	p := &f.reservation.Plan
	p.Members[1].Writer = true
	p.Members[2].Writer, p.Members[2].HTTP = false, false
	p.Services[4].Replicas = [3]int{2, 2, 0}
	for i := range p.Members {
		m := &f.reservation.Report.Members[i]
		m.FreePorts = nil
		for _, port := range p.MemberPorts(i) {
			m.FreePorts = append(m.FreePorts, port)
		}
	}
	f.render(t)
	a, err := NewAllocation(f.reservation, f.stage, f.now)
	if err != nil {
		t.Fatal(err)
	}
	s := serverFixture(t, a)
	if s.ID != a.ID || s.AllocationID != a.ID || s.Scope != a.Scope || s.State != "prepared" || s.Generation != 1 ||
		s.Slug != "bee-1" || s.ConfigSHA256 != a.ConfigSHA256 || !nodeidentity.ValidFingerprint(s.ManifestSHA256) ||
		!s.CreatedAt.After(f.stage.ExpiresAt) || ValidateServer(s, a) != nil {
		t.Fatal("manifest lost its allocation binding")
	}
	for i, m := range s.Members {
		if m.Seat != a.Members[i].Seat || m.NodeID != p.Members[i].NodeID || m.Generation != p.Members[i].Generation ||
			m.Initialization != a.Database.Members[i].Initialization || !reflect.DeepEqual(m.Ports, p.MemberPorts(i)) || len(m.Replicas) != 6 {
			t.Fatalf("incorrect seat %d", i)
		}
		for _, service := range p.Services {
			if n, ok := m.Replicas[service.Name]; !ok || n != service.Replicas[i] {
				t.Fatalf("seat %d missing the planned replica count for %s", i, service.Name)
			}
		}
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var saved contracts.HAServer
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	saved.CreatedAt = saved.CreatedAt.In(time.FixedZone("UTC+8", 8*3600))
	retry, err := NewServer(a, s.Slug, saved.CreatedAt)
	if err != nil || !reflect.DeepEqual(retry, s) || ValidateServer(saved, a) != nil {
		t.Fatal("JSON or timezone changed the manifest")
	}
	s.Members[0].Ports["writer"]++
	s.Members[0].Replicas["gateway"]++
	if ValidateServer(retry, a) != nil || ValidateServer(saved, a) != nil {
		t.Fatal("server manifests share mutable data")
	}
}

func TestNewServerRequiresValidAllocationSlugAndClock(t *testing.T) {
	a := allocationFixture(t)
	reject := func(a contracts.HAAllocation, slug string, at time.Time) {
		t.Helper()
		if got, err := NewServer(a, slug, at); err == nil || !reflect.DeepEqual(got, contracts.HAServer{}) {
			t.Fatal("invalid input produced a manifest")
		}
	}
	reject(a, "Bee", a.CreatedAt)
	reject(a, "bee", time.Time{})
	reject(a, "bee", a.CreatedAt.Add(-time.Nanosecond))
	reject(a, "bee", time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC))
	a.State = "released"
	reject(a, "bee", a.CreatedAt)
	a.State = "allocated"
	a.ConfigSHA256 = strings.Repeat("0", 64)
	reject(a, "bee", a.CreatedAt)
	for _, mutate := range []func(*contracts.HAAllocation){
		func(a *contracts.HAAllocation) { a.Plan.Services[0].Name = a.Plan.Services[1].Name },
		func(a *contracts.HAAllocation) { a.Plan.Services[1].Replicas[2] = -1 },
		func(a *contracts.HAAllocation) { a.Plan.Ingress.HTTPPort = a.Plan.Ingress.SessionPort },
		func(a *contracts.HAAllocation) { a.Plan.Ingress.TransactionPort = 65536 },
	} {
		a := allocationFixture(t)
		mutate(&a)
		var err error
		a.ConfigSHA256, err = allocationDigest(a)
		if err != nil {
			t.Fatal(err)
		}
		reject(a, "bee", a.CreatedAt)
	}
}

func TestValidateServerBindsManifestToAllocation(t *testing.T) {
	a := allocationFixture(t)
	for name, mutate := range map[string]func(*contracts.HAServer){
		"ID":              func(s *contracts.HAServer) { s.ID = strings.Repeat("f", 32) },
		"allocation ID":   func(s *contracts.HAServer) { s.AllocationID = strings.Repeat("a", 32) },
		"scope":           func(s *contracts.HAServer) { s.Scope = "other" },
		"config digest":   func(s *contracts.HAServer) { s.ConfigSHA256 = strings.Repeat("f", 64) },
		"generation":      func(s *contracts.HAServer) { s.Generation++ },
		"seat":            func(s *contracts.HAServer) { s.Members[0].Seat = "B" },
		"node":            func(s *contracts.HAServer) { s.Members[2].NodeID = "other" },
		"node generation": func(s *contracts.HAServer) { s.Members[2].Generation++ },
		"initialization":  func(s *contracts.HAServer) { s.Members[1].Initialization = "bootstrap" },
		"port":            func(s *contracts.HAServer) { s.Members[2].Ports["http"]++ },
		"replicas":        func(s *contracts.HAServer) { delete(s.Members[1].Replicas, "functions") },
		"state":           func(s *contracts.HAServer) { s.State = "running" },
	} {
		t.Run(name, func(t *testing.T) {
			s := serverFixture(t, a)
			mutate(&s)
			var err error
			s.ManifestSHA256, err = manifestDigest(s)
			if err != nil {
				t.Fatal(err)
			}
			if ValidateServer(s, a) == nil {
				t.Fatal("recomputed digest bypassed the allocation binding")
			}
			if db, err := ServerDatabase(s, a); err == nil || db != nil {
				t.Fatal("detached manifest returned a database")
			}
		})
	}
	for _, mutate := range []func(*contracts.HAServer){
		func(s *contracts.HAServer) { s.ManifestSHA256 = strings.Repeat("f", 64) },
		func(s *contracts.HAServer) { s.Slug = "other" },
		func(s *contracts.HAServer) { s.CreatedAt = s.CreatedAt.Add(time.Nanosecond) },
	} {
		s := serverFixture(t, a)
		mutate(&s)
		if ValidateServer(s, a) == nil {
			t.Fatal("unrecorded manifest change was accepted")
		}
	}
}

func TestServerDatabaseUsesOnlyAnActiveStoredSnapshot(t *testing.T) {
	a := allocationFixture(t)
	// A previous renderer may have written settings absent from the current one.
	a.Database.Members[0].Patroni["historic"] = 42
	var err error
	a.ConfigSHA256, err = allocationDigest(a)
	if err != nil {
		t.Fatal(err)
	}
	s := serverFixture(t, a)
	db, err := ServerDatabase(s, a)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(db)
	want, wantErr := json.Marshal(a.Database)
	if err != nil || wantErr != nil || !bytes.Equal(got, want) {
		t.Fatal("returned a different version of the stored configuration")
	}
	clear(db.Writer)
	db.Members[1].EtcdArgs[0] = "changed"
	db.Members[2].Patroni["scope"] = "changed"
	if ValidateServer(s, a) != nil {
		t.Fatal("returned preview aliases the stored allocation")
	}
	for _, states := range []struct {
		server, allocation string
		readable           bool
	}{{"prepared", "released", false}, {"retired", "allocated", true}, {"retired", "released", true}} {
		s.State, a.State = states.server, states.allocation
		if (ValidateServer(s, a) == nil) != states.readable {
			t.Fatalf("unexpected history visibility for %s/%s", s.State, a.State)
		}
		if db, err := ServerDatabase(s, a); err == nil || db != nil {
			t.Fatalf("inactive %s/%s returned a database", s.State, a.State)
		}
	}
}
