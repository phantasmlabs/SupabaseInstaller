package hapgprimary

import (
	_ "embed"
)

// LeaderTerm binds a particular acquisition of Patroni's lease to the SQL
// timeline. A restarted etcd cluster must be enrolled separately.
type LeaderTerm struct {
	Scope, SystemID, Seat string
	Cluster               uint64
	Revision, Lease       int64
	Timeline              uint32
}
