CREATE TABLE ha_switches (
 id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
 primary_id TEXT NOT NULL REFERENCES ha_primaries(id) CHECK(primary_id<>id),
 leader TEXT NOT NULL CHECK(leader IN ('A','B','C')),
 target TEXT NOT NULL CHECK(target IN ('A','B','C')),
 state TEXT NOT NULL CHECK(state IN ('switching','active','closed')),
 claimed INTEGER NOT NULL CHECK(claimed IN (0,1)),
 created_at_ns INTEGER NOT NULL,
 updated_at_ns INTEGER NOT NULL CHECK(updated_at_ns>=created_at_ns),
 CHECK((state='switching' AND leader<>target AND (leader='A' OR target='A'))
    OR (state='active' AND leader=target AND leader<>'A' AND claimed=0)
    OR (state='closed' AND leader='A' AND target='A' AND claimed=0))
) STRICT;
CREATE UNIQUE INDEX ha_switch_open ON ha_switches(primary_id) WHERE state<>'closed';
-- Both replicas must stay attached until A has resumed leadership and all
-- temporary tags have been removed. Their existing trigger pins the primary.
CREATE TRIGGER ha_switch_pin_standbys
BEFORE UPDATE OF state ON ha_standbys
WHEN EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=OLD.primary_id AND state<>'closed')
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_switch_insert
BEFORE INSERT ON ha_switches
WHEN NEW.state<>'switching' OR NEW.leader<>'A' OR NEW.claimed<>1
 OR EXISTS(SELECT 1 FROM ha_switches WHERE id=NEW.id OR (primary_id=NEW.primary_id AND (state<>'closed' OR updated_at_ns>=NEW.created_at_ns)))
 OR (SELECT count(*) FROM ha_standbys WHERE primary_id=NEW.primary_id AND state='running' AND updated_at_ns<=NEW.created_at_ns)<>2
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_switch_keep_identity
BEFORE DELETE ON ha_switches
BEGIN
 SELECT RAISE(ABORT,'HA switch identity cannot be reused');
END;
CREATE TRIGGER ha_switch_transition
BEFORE UPDATE ON ha_switches
WHEN NEW.id<>OLD.id OR NEW.primary_id<>OLD.primary_id OR NEW.created_at_ns<>OLD.created_at_ns
 OR OLD.state='closed' OR NEW.updated_at_ns<OLD.updated_at_ns OR NOT (
 (NEW.claimed=1 AND NEW.state='switching' AND NEW.updated_at_ns>OLD.updated_at_ns
   AND NEW.leader=OLD.leader AND (OLD.state='active' OR NEW.target=OLD.target))
 OR (OLD.claimed=1 AND NEW.claimed=0 AND
   ((NEW.state='switching' AND NEW.leader=OLD.leader AND NEW.target=OLD.target)
   OR (NEW.state<>'switching' AND NEW.leader IN (OLD.leader,OLD.target)))))
BEGIN
 SELECT RAISE(ABORT,'invalid HA switch transition');
END;
