-- One attempt retains its three node receipts through interrupted startup and
-- shutdown. A certificate deadline alone never proves a container has stopped.
CREATE TABLE ha_dcs (
  id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  server_id TEXT NOT NULL REFERENCES ha_servers(id) CHECK(server_id<>id),
  workspace_id TEXT NOT NULL REFERENCES ha_workspaces(id) CHECK(workspace_id<>id),
  trust_id TEXT NOT NULL REFERENCES ha_trusts(id) CHECK(trust_id<>id),
  manifest_sha256 TEXT NOT NULL CHECK(length(manifest_sha256)=64 AND manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
  state TEXT NOT NULL CHECK(state IN ('starting','running','stopping','stopped')),
  created_at_ns INTEGER NOT NULL,
  updated_at_ns INTEGER NOT NULL CHECK(updated_at_ns>=created_at_ns),
  a_state TEXT NOT NULL CHECK(a_state IN ('pending','started','stopped')),
  b_state TEXT NOT NULL CHECK(b_state IN ('pending','started','stopped')),
  c_state TEXT NOT NULL CHECK(c_state IN ('pending','started','stopped')),
  CHECK(state IN ('stopping','stopped') OR (a_state<>'stopped' AND b_state<>'stopped' AND c_state<>'stopped')),
  CHECK(state<>'running' OR (a_state='started' AND b_state='started' AND c_state='started')),
  CHECK(state<>'stopped' OR (a_state='stopped' AND b_state='stopped' AND c_state='stopped'))
) STRICT;
CREATE UNIQUE INDEX ha_dcs_active_server ON ha_dcs(server_id) WHERE state<>'stopped';

CREATE TRIGGER ha_dcs_no_replacement
BEFORE INSERT ON ha_dcs
WHEN EXISTS(SELECT 1 FROM ha_dcs WHERE id=NEW.id OR (server_id=NEW.server_id AND state<>'stopped'))
  OR NEW.state<>'starting' OR NEW.a_state<>'pending' OR NEW.b_state<>'pending' OR NEW.c_state<>'pending'
  OR NOT EXISTS(
    SELECT 1 FROM ha_servers s JOIN ha_workspaces w ON w.server_id=s.id JOIN ha_trusts t ON t.server_id=s.id
    WHERE s.id=NEW.server_id AND s.state='prepared' AND w.id=NEW.workspace_id AND w.state='ready'
      AND t.id=NEW.trust_id AND t.state='installed' AND w.manifest_sha256=NEW.manifest_sha256 AND t.manifest_sha256=NEW.manifest_sha256)
BEGIN
  SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_dcs_identity_immutable
BEFORE UPDATE OF id,server_id,workspace_id,trust_id,manifest_sha256,created_at_ns ON ha_dcs
BEGIN
  SELECT RAISE(ABORT,'immutable HA DCS identity');
END;
CREATE TRIGGER ha_dcs_keep_identity
BEFORE DELETE ON ha_dcs
BEGIN
  SELECT RAISE(ABORT,'HA DCS identity cannot be reused');
END;
CREATE TRIGGER ha_dcs_state_transition
BEFORE UPDATE ON ha_dcs
WHEN OLD.state='stopped' OR NEW.updated_at_ns<OLD.updated_at_ns
  OR (OLD.state='starting' AND NEW.state='stopped')
  OR (OLD.state='running' AND NEW.state<>'stopping')
  OR (OLD.state='stopping' AND NEW.state NOT IN ('stopping','stopped'))
  OR (OLD.state<>'stopping' AND NEW.state='stopping' AND
      (NEW.a_state<>OLD.a_state OR NEW.b_state<>OLD.b_state OR NEW.c_state<>OLD.c_state))
  OR (OLD.a_state<>NEW.a_state AND NEW.a_state<>CASE OLD.state WHEN 'stopping' THEN 'stopped' ELSE 'started' END)
  OR (OLD.b_state<>NEW.b_state AND NEW.b_state<>CASE OLD.state WHEN 'stopping' THEN 'stopped' ELSE 'started' END)
  OR (OLD.c_state<>NEW.c_state AND NEW.c_state<>CASE OLD.state WHEN 'stopping' THEN 'stopped' ELSE 'started' END)
BEGIN
  SELECT RAISE(ABORT,'invalid HA DCS transition');
END;

-- The delivery CAS maps zero changed rows to ErrHAConflict. Always gate the
-- transition into removing, before the first remote cleanup request.
CREATE TRIGGER ha_dcs_pin_workspace
BEFORE UPDATE OF state ON ha_workspaces
WHEN EXISTS(SELECT 1 FROM ha_dcs WHERE server_id=OLD.server_id AND workspace_id=OLD.id AND state<>'stopped')
BEGIN
  SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_dcs_pin_trust
BEFORE UPDATE OF state ON ha_trusts
WHEN EXISTS(SELECT 1 FROM ha_dcs WHERE server_id=OLD.server_id AND trust_id=OLD.id AND state<>'stopped')
BEGIN
  SELECT RAISE(IGNORE);
END;
