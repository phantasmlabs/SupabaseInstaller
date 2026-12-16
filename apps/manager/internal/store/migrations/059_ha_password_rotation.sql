-- Preserve both encrypted identities until the operator releases this exact
-- maintenance hold. No plaintext or SSH config enters the Manager database.
CREATE TABLE ha_password_rotations (
 server_id TEXT PRIMARY KEY REFERENCES ha_servers(id),
 hold_id TEXT NOT NULL UNIQUE REFERENCES ha_maintenance(id) ON DELETE CASCADE,
 run_id TEXT NOT NULL,
 config_sha256 TEXT NOT NULL CHECK(length(config_sha256)=64 AND config_sha256 NOT GLOB '*[^0-9a-f]*'),
 phase TEXT NOT NULL CHECK(phase IN ('applying','applied','rolling_back','rolled_back')),
 old_nonce BLOB NOT NULL CHECK(length(old_nonce)=12),
 old_cipher BLOB NOT NULL CHECK(length(old_cipher)>16),
 new_nonce BLOB NOT NULL CHECK(length(new_nonce)=12 AND new_nonce<>old_nonce),
 new_cipher BLOB NOT NULL CHECK(length(new_cipher)>16 AND new_cipher<>old_cipher)
) STRICT;

CREATE TRIGGER ha_password_hold_delete BEFORE DELETE ON ha_maintenance
WHEN EXISTS(SELECT 1 FROM ha_password_rotations WHERE hold_id=OLD.id AND phase IN ('applying','rolling_back'))
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER ha_password_hold_update BEFORE UPDATE ON ha_maintenance
WHEN EXISTS(SELECT 1 FROM ha_password_rotations WHERE hold_id=OLD.id AND phase IN ('applying','rolling_back'))
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER ha_password_pin_standby BEFORE UPDATE OF state ON ha_standbys
WHEN EXISTS(SELECT 1 FROM ha_password_rotations r JOIN ha_primaries p ON p.dcs_id=r.run_id
 WHERE p.id=OLD.primary_id AND r.phase IN ('applying','rolling_back'))
BEGIN SELECT RAISE(IGNORE); END;

DROP TRIGGER ha_server_envelope_immutable;
CREATE TRIGGER ha_server_envelope_immutable
BEFORE UPDATE OF envelope_version,nonce,ciphertext ON ha_servers
WHEN OLD.state<>'prepared' OR (NEW.state<>'retired' AND NOT EXISTS(
 SELECT 1 FROM ha_password_rotations r JOIN ha_maintenance h
 ON h.server_id=r.server_id AND h.id=r.hold_id AND h.run_id=r.run_id
 WHERE r.server_id=OLD.id AND NEW.envelope_version=OLD.envelope_version AND (
 (r.phase='applying' AND OLD.nonce=r.old_nonce AND OLD.ciphertext=r.old_cipher
   AND NEW.nonce=r.new_nonce AND NEW.ciphertext=r.new_cipher)
 OR (r.phase='rolling_back' AND OLD.nonce=r.new_nonce AND OLD.ciphertext=r.new_cipher
   AND NEW.nonce=r.old_nonce AND NEW.ciphertext=r.old_cipher)
 )))
BEGIN SELECT RAISE(ABORT,'immutable HA server credentials'); END;
