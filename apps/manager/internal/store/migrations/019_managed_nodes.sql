-- Remote nodes are independent of project placement. The built-in local
-- deployment never needs an invitation, an agent certificate or a row here.
CREATE TABLE managed_nodes (
  id TEXT PRIMARY KEY CHECK (id <> 'local'),
  address TEXT NOT NULL,
  failure_domain TEXT NOT NULL,
  fingerprint TEXT NOT NULL CHECK (length(fingerprint)=64 AND fingerprint NOT GLOB '*[^0-9a-f]*'),
  generation INTEGER NOT NULL CHECK (generation > 0),
  state TEXT NOT NULL CHECK (state IN ('pending','active','revoked')),
  created_at_ns INTEGER NOT NULL,
  changed_at_ns INTEGER NOT NULL,
  expires_at_ns INTEGER,
  last_seen_ns INTEGER,
  capability_version INTEGER NOT NULL DEFAULT 0 CHECK (
    (capability_version=0 AND last_seen_ns IS NULL) OR
    (capability_version=1 AND last_seen_ns IS NOT NULL)
  ),
  invitation_digest BLOB UNIQUE,
  agent_cert BLOB,
  credential_version INTEGER,
  credential_nonce BLOB,
  credential_ciphertext BLOB,

  CHECK (
    (state='pending' AND invitation_digest IS NOT NULL AND length(invitation_digest)=32
      AND expires_at_ns IS NOT NULL AND expires_at_ns > changed_at_ns)
    OR (state<>'pending' AND invitation_digest IS NULL AND expires_at_ns IS NULL)
  ),
  CHECK (
    (state='active' AND agent_cert IS NOT NULL AND length(agent_cert)>0
      AND credential_version IS NOT NULL AND credential_version=1
      AND credential_nonce IS NOT NULL AND length(credential_nonce)=12
      AND credential_ciphertext IS NOT NULL AND length(credential_ciphertext)>16)
    OR (state<>'active' AND agent_cert IS NULL AND credential_version IS NULL
      AND credential_nonce IS NULL AND credential_ciphertext IS NULL AND last_seen_ns IS NULL)
  )
) STRICT;

-- Expired conflicting invitations are retired in the transaction that
-- reassigns their address or fingerprint. Retain the ID for fenced rotation.
CREATE UNIQUE INDEX managed_nodes_live_address ON managed_nodes(address) WHERE state<>'revoked';
CREATE UNIQUE INDEX managed_nodes_live_fingerprint ON managed_nodes(fingerprint) WHERE state<>'revoked';
