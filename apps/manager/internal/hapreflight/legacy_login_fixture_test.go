package hapreflight
import("context";"time";"supabase-manager/internal/contracts")
type switchFixture struct {
 expires time.Time
 leader string
 server contracts.HAServer
 saved contracts.HAAllocation
 p contracts.HAPrimary
 d contracts.HADCS
 standbys []contracts.HAStandby
}
func(f *switchFixture)HAPrimaries(context.Context)([]contracts.HAPrimary,error){return []contracts.HAPrimary{f.p},nil}
func(f *switchFixture)HADCS(context.Context,string)(contracts.HADCS,error){return f.d,nil}
func(f *switchFixture)HAServer(context.Context,string)(contracts.HAServer,error){return f.server,nil}
func(f *switchFixture)HAAllocation(context.Context,string)(contracts.HAAllocation,error){return f.saved,nil}
func(f *switchFixture)HAWorkspace(context.Context,string)(contracts.HAWorkspace,error){return contracts.HAWorkspace{ServerID:"server"},nil}
func (f *switchFixture) HATrust(context.Context, string) (contracts.HATrust, error) {
	return contracts.HATrust{ServerID: "server", ExpiresAt: f.expires}, nil
}
func (f *switchFixture) HAPrimary(context.Context, string) (contracts.HAPrimary, error) {
	return f.p, nil
}
func (f *switchFixture) HAStandbys(context.Context) ([]contracts.HAStandby, error) {
	return f.standbys, nil
}
func newSwitchFixture() (*switchFixture, Reservations) {
	f := &switchFixture{leader: "A", expires: time.Now().Add(time.Hour)}
	f.server.ID, f.server.State = "server", "prepared"
	f.saved.ID = "server"
	f.saved.Plan.Replication = "strict_sync"
	f.p = contracts.HAPrimary{ID: "primary", ServerID: "server", DCSID: "dcs", SystemID: "42", SeedID: "seed", State: "running"}
	f.d = contracts.HADCS{ID: "dcs", ServerID: "server", State: "running"}
	for i, seat := range []string{"A", "B", "C"} {
		f.server.Members[i].Seat = seat
		if i > 0 {
			f.standbys = append(f.standbys, contracts.HAStandby{ID: "run" + seat, Seat: seat, ServerID: "server", PrimaryID: "primary", SystemID: "42", SeedID: "seed", DCSID: "dcs", State: "running"})
		}
	}
	return f, Reservations{Store: f}
}
