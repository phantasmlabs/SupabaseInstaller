package hapgprimary

import ()

// CleanStandby names only the newly created volume. Start must atomically
// recheck local maintenance authority and ownership, keep the original
// offline, prohibit promotion and exclude all client traffic.
type CleanStandby struct {
	Volume, Binding, Seat string
	Leader                LeaderTerm
}
