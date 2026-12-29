package hapreflight

import (
	"context"
	"errors"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"sync/atomic"
	"testing"
	"time"
)

type reservationFixture struct {
	ReservationStore
	held        contracts.HAReservation
	verified    atomic.Int32
	checks      int
	failAfter   bool
	unsupported bool
}

func (*reservationFixture) ApplyHAPrimary(context.Context, contracts.HAPrimaryRequest) error {
	panic("unexpected primary request")
}
func (*reservationFixture) ApplyHASeed(context.Context, contracts.HASeedRequest) (string, error) {
	panic("unexpected seed request")
}
func (*reservationFixture) ApplyHADCS(context.Context, contracts.HADCSRequest) error {
	panic("unexpected etcd request")
}
func (f *reservationFixture) ReserveHA(_ context.Context, r contracts.HAReservation) error {
	f.held = r
	return nil
}
func (f *reservationFixture) HAReservation(_ context.Context, id string) (contracts.HAReservation, error) {
	return f.held, nil
}
func (f *reservationFixture) CheckHAReservation(_ context.Context, r contracts.HAReservation) error {
	f.checks++
	if f.failAfter && f.verified.Load() > 0 {
		return store.ErrNotFound
	}
	return nil
}
func (f *reservationFixture) VerifyHA(_ context.Context, r contracts.HAPrepareRequest) error {
	f.verified.Add(1)
	if !r.ValidAt(time.Now()) || r.ReservationID != f.held.ID {
		return errors.New("invalid")
	}
	if r.Seat == "C" && f.unsupported {
		return nodes.ErrHAPrepareUnsupported
	}
	return nil
}

func TestReservationsFenceAgentReplies(t *testing.T) {
	for _, mode := range []string{"fresh", "restore", "release", "rotate", "unsupported", "different_build", "different_domain", "missing_point", "busy"} {
		t.Run(mode, func(t *testing.T) {
			s, a, p := fixture()
			if mode == "fresh" {
				p.SourceProjectID = ""
				p.RecoveryPointID = ""
			}
			if mode == "missing_point" {
				p.RecoveryPointID = ""
			}
			if mode == "busy" {
				a.bad = "busy"
			}
			f := &reservationFixture{unsupported: mode == "unsupported", failAfter: mode == "release"}
			svc := Reservations{Checks: s, Store: f, Agent: f}
			r, err := svc.Reserve(t.Context(), p)
			if mode == "missing_point" || mode == "busy" {
				if !errors.Is(err, store.ErrHAConflict) || f.held.ID != "" {
					t.Fatal("reserved blocked plan")
				}
				return
			}
			if err != nil || len(r.ID) != 32 {
				t.Fatal(err)
			}
			switch mode {
			case "rotate":
				a.data[1].Generation++
			case "different_build":
				f.held.Report.Members[1].AgentSHA256 = "retired"
			case "different_domain":
				a.data[2].FailureDomain = "other-zone"
			}
			v, err := svc.Verify(t.Context(), r.ID)
			if mode == "release" {
				if !errors.Is(err, store.ErrNotFound) || f.checks != 2 || v.Verified || v.DatabasePreview != nil {
					t.Fatal("concurrent release ignored")
				}
				return
			}
			if err != nil || v.Report.DeploymentAllowed {
				t.Fatal(err)
			}
			if mode == "fresh" || mode == "restore" {
				if !v.Verified || v.DatabasePreview == nil || f.verified.Load() != 3 || f.checks != 2 {
					t.Fatalf("incomplete verification: %+v", v.Members)
				}
				expected := "bootstrap"
				if mode == "restore" {
					expected = "restore"
				}
				if v.DatabasePreview.Members[0].Initialization != expected {
					t.Fatal("incorrect bootstrap")
				}
			} else {
				if v.Verified || v.DatabasePreview != nil {
					t.Fatal("verified blocked plan")
				}
				if mode == "unsupported" {
					if f.verified.Load() != 3 || !v.Members[0].Verified || v.Members[2].Verified {
						t.Fatal("wrong seat result")
					}
				} else if f.verified.Load() != 0 {
					t.Fatal("sent request despite drift")
				}
			}
		})
	}
}

func (*reservationFixture) ApplyHAStandby(context.Context, contracts.HAStandbyRequest) ([]byte, error) {
	panic("unexpected standby request")
}

func (*reservationFixture) ApplyHAGateway(context.Context, contracts.HAGatewayRequest) error {
	panic("unexpected gateway request")
}

func (*reservationFixture) ApplyHAApp(context.Context, contracts.HAAppRequest) error {
	panic("unexpected app request")
}

func (*reservationFixture) ApplyHAWriter(context.Context, contracts.HAWriterRequest) error {
	panic("unexpected proxy request")
}
func (*reservationFixture) ApplyHASwitch(context.Context, contracts.HASwitchRequest) error {
	panic("unexpected switch request")
}
