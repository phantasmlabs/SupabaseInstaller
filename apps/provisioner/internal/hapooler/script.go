// Package hapooler supplies the cluster-only Supavisor bootstrap and
// maintenance commands. Never install the maintenance command as a startup hook.
package hapooler

import _ "embed"

//go:embed tenant.exs
var program string

// As in the pinned release, starting the Supavisor application briefly opens
// listeners during eval. Keep ingress closed during initialization and moves.
//
// Script creates or reconciles a tenant without changing its destination.
func Script() []byte { return []byte("operation = :bootstrap\n" + program) }

// MoveScript updates only the host and port of a drained tenant. The caller
// must stop all pool replicas, verify the drain, and provide HA_POOL_DRAINED=yes,
// HA_EXPECT_TENANT_ID (row UUID), HA_PREVIOUS_HOST and HA_PREVIOUS_PORT.
// To roll back before restarting listeners, reverse the old and desired
// endpoints, including DATABASE_URL, keeping the same UUID and external ID.
func MoveScript() []byte { return []byte("operation = :move\n" + program) }

//go:embed verify.exs
var verifyProgram string

// VerifyScript checks the current tenant against HA_EXPECT_TENANT_ID and the
// configured endpoint in a read-only transaction without starting listeners.
// Run with the previous configuration before draining and the new one after
// MoveScript commits. A successful check does not certify a traffic drain.
func VerifyScript() []byte { return []byte(verifyProgram) }
