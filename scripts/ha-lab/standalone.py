"""Boot and write-test an isolated, independent physical copy of this lab's current primary."""
import time

from fixture import NODES
from scenarios import CUSTOM, PGDATA, require, wait

COPY = """
test -z "$(ls -A /copy)"
chown postgres:postgres /copy
chmod 700 /copy
su-exec postgres pg_basebackup -w -h "$SOURCE" -U ha_repl -D /copy --checkpoint=fast --wal-method=stream --manifest-checksums=SHA256
exec su-exec postgres pg_verifybackup /copy
"""
# PGDATA contains a Patroni-generated postgresql.conf. Boot via the image's
# own config with explicit standalone overrides, without running first-install
# migrations or activating any HA agent. Leave all source volumes untouched.
BOOT = """
test -s "$PGDATA/PG_VERSION"
test ! -e "$PGDATA/standby.signal"
test ! -e "$PGDATA/recovery.signal"
test -s /etc/postgresql-custom/pgsodium_root.key
mkdir -p /var/run/postgresql
chown postgres:postgres /var/run/postgresql
exec su-exec postgres postgres -D "$PGDATA" \
  -c config_file=/etc/postgresql/postgresql.conf \
  -c listen_addresses=127.0.0.1 -c shared_buffers=48MB -c wal_level=logical \
  -c max_connections=100 -c max_wal_senders=10 -c max_replication_slots=10 \
  -c primary_conninfo= -c primary_slot_name= -c synchronous_standby_names= \
  -c archive_mode=off -c archive_command= -c sync_replication_slots=off \
  -c logging_collector=off -c log_min_messages=warning
"""


def standalone(lab, leader):
    require(leader in NODES and lab.stable(leader) and lab.replicated(),
            "a stable and fully replicated source is required")
    started = time.monotonic()
    lab.data["standalone"] = lab.d.volume("data-standalone")
    lab.custom["standalone"] = lab.d.volume("custom-standalone")
    lab.copy_config(leader, "standalone")
    data = lab.data["standalone"]
    copy = lab.d.create("basebackup", COPY, mounts=[(data, "/copy", False)],
                        env={"SOURCE": leader, "PGPASSWORD": lab.password, "PGCONNECT_TIMEOUT": "3"}, memory=192)
    require(lab.d.command("wait", copy, timeout=100) == "0", "standalone physical backup failed")
    lab.d.discard("basebackup")
    require(lab.stable(leader), "source role changed during standalone backup")
    node = lab.d.create("standalone", BOOT, offline=True, memory=640, env={"PGDATA": PGDATA},
                        mounts=[(data, PGDATA, False), (lab.custom["standalone"], CUSTOM, False)])
    require(lab.d.command("inspect", "--format", "{{.HostConfig.NetworkMode}}", node) == "none",
            "standalone copy was not isolated")
    wait("offline standalone recovery", lambda: lab.role("standalone") == "primary", limit=70)
    require(lab.replicated(["standalone"]), "standalone copy differs from the client acknowledgement ledger")
    for role in ("standalone", leader):
        state = lab.sql(role, "SELECT id FROM auth.users ORDER BY id;")
        require(state.splitlines() == sorted(lab.users), "standalone Auth identities do not match")
    settings = lab.sql("standalone", """
        SELECT current_setting('primary_conninfo')='',current_setting('primary_slot_name')='',
               current_setting('synchronous_standby_names')='', current_setting('archive_mode')='off',
               current_setting('sync_replication_slots')='off',NOT EXISTS(SELECT 1 FROM pg_stat_wal_receiver);""")
    require(settings == "t|t|t|t|t|t", "standalone copy still has cluster dependencies")
    hashes = {lab.d.run(role, "sha256sum", CUSTOM + "/pgsodium_root.key").split()[0]
              for role in ("standalone", leader)}
    require(len(hashes) == 1, "standalone root key differs")
    result = lab.sql("standalone", f"INSERT INTO public.ha_commits VALUES(-2,'{lab.owner}') RETURNING id;")
    require(result == "-2" and lab.sql("standalone", "SELECT count(*) FROM public.ha_commits WHERE id=-2;") == "1",
            "standalone test transaction was not durable across connections")
    require(lab.stable(leader) and lab.replicated(), "standalone write unexpectedly affected the source")
    lab.log("independent offline physical copy accepted a private write", source=leader,
            confirmedRows=len(lab.writes), sameSystemID=True, samePrivateKey=True, authUsers=2,
            verifiedBackup=True,
            standaloneOnlyWrite=True, isolatedNetwork=True, elapsedMs=round((time.monotonic() - started) * 1000))
