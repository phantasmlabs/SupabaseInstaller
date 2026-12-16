package habootstrap

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

func allocationFixture(t *testing.T) contracts.HAAllocation {
	t.Helper()
	s := fixture(t, "strict_sync")
	a, err := NewAllocation(s.reservation, s.stage, s.now)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestNewAllocationRetainsVerifiedSnapshot(t *testing.T) {
	for _, policy := range []string{"async", "strict_sync"} {
		s := fixture(t, policy)
		want, err := Assemble(s.stage, s.reservation, s.files, s.now)
		if err != nil {
			t.Fatal(err)
		}
		clear(s.files[:])
		now := s.now.Add(123456789 * time.Nanosecond).In(time.FixedZone("UTC+8", 8*3600))
		a, err := NewAllocation(s.reservation, s.stage, now)
		if err != nil || a.State != "allocated" || a.ID != s.reservation.ID || a.StageID != s.stage.ID ||
			a.Scope != want.Scope || a.CreatedAt != now.UTC() || a.Members != s.stage.Members ||
			!reflect.DeepEqual(a.Plan, s.reservation.Plan) || !reflect.DeepEqual(a.Database, *want) ||
			!nodeidentity.ValidFingerprint(a.ConfigSHA256) || ValidateAllocation(a) != nil {
			t.Fatalf("allocation did not preserve the %s snapshot: %v", policy, err)
		}
		again, err := NewAllocation(s.reservation, s.stage, now.UTC())
		if err != nil || again.ConfigSHA256 != a.ConfigSHA256 {
			t.Fatal("same evidence and instant changed the digest")
		}
		s.reservation.Plan.Services[0].Replicas[0]++
		s.stage.Members[1].State = "discarded"
		again.Database.Members[0].Patroni["name"] = "changed"
		clear(again.Database.Writer)
		if err := ValidateAllocation(a); err != nil {
			t.Fatal("allocation retained mutable input or shared renderer data")
		}
	}
}

func TestNewAllocationRejectsUnverifiedEvidence(t *testing.T) {
	for name, mutate := range map[string]func(*sample){
		"expired":           func(s *sample) { s.now = s.stage.ExpiresAt },
		"wrong reservation": func(s *sample) { s.stage.ReservationID = strings.Repeat("a", 32) },
		"another attempt":   func(s *sample) { s.stage.ID = strings.Repeat("b", 32) },
		"digest":            func(s *sample) { s.stage.Members[2].SHA256 = strings.Repeat("f", 64) },
		"not verified":      func(s *sample) { s.stage.Members[1].State = "staged" },
		"report missing":    func(s *sample) { s.reservation.Report.Members = nil },
		"new generation":    func(s *sample) { s.reservation.Plan.Members[0].Generation++ },
		"restore":           func(s *sample) { s.reservation.Plan.SourceProjectID = "backup" },
	} {
		t.Run(name, func(t *testing.T) {
			s := fixture(t, "strict_sync")
			mutate(&s)
			if a, err := NewAllocation(s.reservation, s.stage, s.now); err == nil || !reflect.DeepEqual(a, contracts.HAAllocation{}) {
				t.Fatal("invalid evidence yielded an allocation")
			}
		})
	}
}

func TestValidateAllocationSurvivesStorageAndRelease(t *testing.T) {
	a := allocationFixture(t)
	// Simulate a historic renderer and a lease that expired many years ago.
	a.CreatedAt = time.Date(2005, 5, 4, 3, 2, 1, 999999999, time.UTC)
	a.Database.Members[0].Patroni["loop_wait"] = 7
	a.Database.Writer = json.RawMessage(`{"z":2,"a":{"b":true,"a":1}}`)
	var err error
	a.ConfigSHA256, err = allocationDigest(a)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var stored contracts.HAAllocation
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	stored.Database.Writer = json.RawMessage(`{ "a": {"a":1.0, "b": true}, "z":2 }`)
	stored.CreatedAt = stored.CreatedAt.In(time.FixedZone("UTC-5", -5*3600))
	for _, state := range []string{"allocated", "released"} {
		stored.State = state
		if err := ValidateAllocation(stored); err != nil {
			t.Fatalf("could not read historic %s allocation: %v", state, err)
		}
	}
}

func TestValidateAllocationProtectsImmutableFields(t *testing.T) {
	for name, mutate := range map[string]func(*contracts.HAAllocation){
		"digest":         func(a *contracts.HAAllocation) { a.ConfigSHA256 = strings.Repeat("0", 64) },
		"stage":          func(a *contracts.HAAllocation) { a.StageID = strings.Repeat("a", 32) },
		"time":           func(a *contracts.HAAllocation) { a.CreatedAt = a.CreatedAt.Add(time.Nanosecond) },
		"plan":           func(a *contracts.HAAllocation) { a.Plan.Ingress.HTTPHost = "other.example.test" },
		"generation":     func(a *contracts.HAAllocation) { a.Plan.Members[2].Generation++ },
		"member":         func(a *contracts.HAAllocation) { a.Members[0].SHA256 = strings.Repeat("f", 64) },
		"database":       func(a *contracts.HAAllocation) { a.Database.Members[0].EtcdArgs[0] = "--other" },
		"nested data":    func(a *contracts.HAAllocation) { a.Database.Members[1].Patroni["other"] = true },
		"invalid JSON":   func(a *contracts.HAAllocation) { a.Database.Writer = json.RawMessage("{") },
		"duplicate keys": func(a *contracts.HAAllocation) { a.Database.Writer = json.RawMessage(`{"a":1,"a":1}`) },
	} {
		t.Run(name, func(t *testing.T) {
			a := allocationFixture(t)
			a.State = "released"
			mutate(&a)
			if ValidateAllocation(a) == nil {
				t.Fatal("corrupt record accepted")
			}
		})
	}
}

func TestValidateAllocationChecksBindingsIndependentlyOfDigest(t *testing.T) {
	for name, mutate := range map[string]func(*contracts.HAAllocation){
		"unknown state":      func(a *contracts.HAAllocation) { a.State = "running" },
		"malformed ID":       func(a *contracts.HAAllocation) { a.StageID = strings.Repeat("A", 32) },
		"zero time":          func(a *contracts.HAAllocation) { a.CreatedAt = time.Time{} },
		"restore":            func(a *contracts.HAAllocation) { a.Plan.RecoveryPointID = "restore" },
		"scope":              func(a *contracts.HAAllocation) { a.Database.Scope = "other" },
		"replication":        func(a *contracts.HAAllocation) { a.Database.Replication = "async" },
		"unverified":         func(a *contracts.HAAllocation) { a.Members[1].State = "pending" },
		"invalid generation": func(a *contracts.HAAllocation) { a.Plan.Members[2].Generation = 0 },
		"seat":               func(a *contracts.HAAllocation) { a.Database.Members[2].Seat = "A" },
		"writer":             func(a *contracts.HAAllocation) { a.Database.Members[0].WriterPort++ },
		"extra bootstrap":    func(a *contracts.HAAllocation) { a.Database.Members[1].Initialization = "bootstrap" },
		"missing patroni":    func(a *contracts.HAAllocation) { a.Database.Members[0].Patroni = nil },
	} {
		t.Run(name, func(t *testing.T) {
			a := allocationFixture(t)
			mutate(&a)
			var err error
			a.ConfigSHA256, err = allocationDigest(a)
			if err != nil {
				t.Fatal(err)
			}
			if ValidateAllocation(a) == nil {
				t.Fatal("invalid bindings accepted")
			}
		})
	}
}
