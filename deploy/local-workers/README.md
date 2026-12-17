# Local Docker worker upgrade

These scripts target the existing private local-lab installation under
`~/.local/share/sbi-live/full`. They require its original compose.yml,
controller.py, haproxy.cfg and lab in the private prev2 directory, plus the
existing binding, manager HA overlay and volumes. Keep all generated files
outside Git. Run install.py only during initial migration. Re-running it
replaces the current Compose environment with the pre-upgrade version.

Use `./lab start`, `./lab status`, `./lab burst` and `./lab stop` from that directory.
Run `python3 scale_pair.py` there to resume reconciliation alone after a host
restart. A process lock allows one host reconciler. It uses local Docker
CLI permissions. No application container needs a Docker socket.

Two permanent network namespaces and an optional third each host a gateway,
a manager HTTP front end, GoTrue, Storage, PostgREST and Edge Runtime.
The threshold is 7 requests/s across API and dashboard entries or 0.85 CPU per worker, with a
45-second cooldown below 2 requests/s and 0.40 CPU. The database stays at three members.
The two SQLite managers share an exclusive writer lock. The host, Docker VM,
local volumes and supervisor remain shared failure domains. Both
published port pairs use separate proxies. Only the primary pair is
configured as the canonical origin. Scaling in can interrupt in-flight work.

Project settings are local to this binding. The controller stores settings in
a private volume. Compose environment variables and Docker inspection expose
function secrets to local Docker administrators. Database backups exclude these
settings and Storage files. Do not use production secrets here.

## Local extensions

The manager HA overlay also loads docker-compose.social.yml and
docker-compose.local-social.yml. The two OAuth gateways use the manager
bridge. The .test domains are placeholders until HTTPS origins and registered
applications exist. Do not register the placeholder URLs with a provider.

The current lab includes two Supavisor processes and two Realtime processes.
The pool frontend binds localhost session port 18432 and transaction port
18543 for tenant local-lab. Only the postgres user has a pool authentication
mapping. Realtime WebSocket traffic uses /realtime/v1/websocket. Realtime
and pool replicas are fixed. Their counters measure TCP availability.
The tenant migration SQL is version-specific to Realtime v2.177.1 and runs
under the database owner. The service account must not administer roles.

The live installation retains the private environment, local keys and
volume contents separately. extras.py and extra_routes.py depend on that
existing deployment and pooler.exs. The supplemental database roles,
logical WAL mode and tenant migrations must be in place before the
reconciler applies extra service settings. The lab is not a fresh-host
installer. Never overwrite a live compose file with the initial templates.
Invocation history stores the latest 2000 response statuses in memory.
It excludes the function console and resets when the controller restarts.

### Studio for local-lab

Copy studio.py and studio.conf into the existing lab directory and run
`python3 studio.py` there with the manager version supporting studioPort.
Start meta, studio and studio-entry through the same sbi-full Compose project
and recreate both managers to load the binding. The ordinary lab start
command includes these services once installed. Studio uses the active
PostgreSQL primary via router:5432 and the project gateway via router:8080.
Its internal project reference is default, scoped to this deployment.

Use the manager on 127.0.0.1:18088 and Open Studio in the project header.
The loopback proxy on 18092 requires the same browser's manager session
for each request. It strips cookies before forwarding to Studio. Do not
publish Studio or postgres-meta directly. Studio and meta are single replicas.

### Local Project Settings extensions

These extensions target the existing local-lab only. The live controller
embeds settings.py and invocations.py. When updating the lab, refresh those
copies before restarting the controller. With the existing Studio setup,
run optional_services.py, logs.py, then keys_install.py in the private
lab directory alongside gateway.cfg, envoy.yaml, kong.yaml, vector.yaml,
api-tls.conf and direct-db.cfg. The scaler also needs rotate_database.py.
The logs installer creates a dedicated local_analytics database and login
if the services are not registered. Its Vector input accepts invocation
metadata on the internal network only. No Docker socket or replication role
is granted. Gateway traffic goes through Envoy or Kong, then through
the worker-local HAProxy on 127.0.0.1:18087. Direct SQL and API TLS are
opt-in loopback ports 18433 and 18443. Settings, generated secrets and
TLS material are private local runtime files readable by Docker administrators.
Never commit them. Password and signing rotations can interrupt clients.

## Local HA upgrade

For a previously generated local-lab, stop the old scale.py reconciler and
save the private generated directory and its keys first. Copy this version
of settings.py, monitor.py, scale_pair.py, resilience.py and object_pool.py
into that directory. Run python3 resilience.py there. Deploy the updated
Manager first (the snapshot schema is strict), then recreate controller and
controller-alt, start pool-alt and reload pool-front and both upstream
proxies. Use the new recovery binary with deploy/docker-compose.recovery.yml.
Start python3 scale_pair.py once. It supervises two processes with one
exclusive owner. Updating the file on disk does not restart running Python.

The optional object_pool.py migration is for the existing lab file layout.
Quiesce writes and confirm the file-backed tenant and bucket inventory first.
It copies current objects into four MinIO volumes, verifies bytes and rolls
the Storage containers. It retains the original file volume. The local
endpoint is private to each worker network namespace. This test deployment
uses a dedicated MinIO administrative key on the internal Docker network.
Use scoped credentials and TLS for a production object store. Restart the
reconciler pair after changing the Python modules. See [drill results](拓扑演练.md).

