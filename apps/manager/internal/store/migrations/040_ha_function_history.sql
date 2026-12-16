-- Staged and superseded versions can be removed to reclaim Manager quota.
-- A selected version must remain available until it is explicitly deselected
-- or the server retires. Selection is frozen throughout application runs.
DROP TRIGGER ha_function_keep_version;
CREATE TRIGGER ha_function_keep_version
BEFORE DELETE ON ha_function_versions
WHEN OLD.active=1 AND EXISTS(SELECT 1 FROM ha_servers WHERE id=OLD.server_id AND state='prepared')
BEGIN
 SELECT RAISE(ABORT,'selected HA function version still owned');
END;
