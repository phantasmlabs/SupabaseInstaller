package hapgprimary

import ()

// TargetReceipt is an authenticated local journal entry, never a sampler RPC.
// Live identity and authority must still be proved after each restart.
type TargetReceipt struct {
	Standby              CleanStandby
	ContainerID          string
	Boot, Lease, Created int64
	Replay               uint64
}
