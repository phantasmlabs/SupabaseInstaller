# Cluster project operations

Projects use one cluster deployment mode. Replication and autoscaling are independent capabilities of the same project. A metrics exporter or recovery report alone does not grant write access.

## Connect an existing installation

Use the existing cluster Manager with its node service enabled. For a Manager-prepared server the project ID is `ha.<server ID>`. For a Kubernetes installation it is `ha.k3s-<install operation>`. IDs use 32 lowercase hex digits. The Manager currently supports one bound Auth target per process. Do not substitute a display name or metrics label for the install operation.

* For Kubernetes, use `CLUSTER_PROJECT_BINDING_FILE` in the Manager environment. The existing `K3S_SOCIAL_BINDING_FILE` with a separate HTTPS `SOCIAL_GATEWAY_ORIGIN` also works. Set only one binding file. The directory, backups and function deployments do not require social login. The binding must match the install record, kube-system namespace UID, private Auth service address and service-role token file. Manager must reach the private Auth service on port 9999. Keep these files private. The social provider editor also needs its gateway.
* For a prepared server use the existing social HA deployment with `HA_SOCIAL_SERVER_ID` matching the prepared identity. The project routes reuse its verified Auth connection. The existing HA function version controls support rolling releases. ZIP selection for a stopped runtime takes effect at startup.
* For database backups use a dedicated private PostgreSQL 17 repository, owned by the worker account with mode 0700. Its existing private `.ha-repository` marker must contain the project ID **without** the leading `ha.`, a slash and the actual PostgreSQL system identifier. Verify this independently before use. For prepared servers the identifier must also match the backup policy. Configure the pinned source in the private pg_service.conf following scripts/migrate-ha-postgres.py. These physical backups contain sensitive data. Use encrypted storage. Object storage and function sources are outside their scope.

## Local worker

For V3 installations with separate Auth, Storage and Realtime Deployments, set
`"independentApps": true` in the worker configuration. The worker checks the
installation annotation on each Deployment and checks the Functions pod
template labels and Deployment UID. Allow GET on these application Deployments
in addition to the database and Functions Deployments.

For inventory only, also set `"readOnly": true`. In this mode the worker only
lists services, functions and backup status. Omit the four PostgreSQL fields.
The backup page reports disabled and the worker rejects mutations. Grant only
GET on the kube-system namespace, the five named Deployments and the active
source ConfigMap. Update the ConfigMap grant after an external release.
For V3 read-only settings, also set `"v3View": true` and add GET on
`<application>-rest` to the same named deployment rule. The six Deployments
are pg, auth, realtime, storage, functions and rest. No Secret or log access
is required. The API reports the observed replica readiness, explicit
non-sensitive settings and individual Function secret environment names.
For a local Nginx API gateway requiring an API key on /rest/v1/, set
`"gateway": "nginx"` and `"gatewayHost": "api.example.com"`. The worker checks
the certificate and expects HTTP 401 through 127.0.0.1:443 without sending a
credential. Omit these fields for other ingress configurations.
An unreported component is not necessarily stopped.

This flag applies to the project socket. Manager's direct Auth and Storage
integrations still use the bound service credential.

Run one supervised Linux process per project with the scripts directory from this checkout. Give it a private, persistent state directory (0700) and a shared socket directory owned by the supervisor account (2750, setgid to the Manager socket group). Only the worker should be able to write the socket directory. Do not expose the socket over the network.

Example private JSON configuration with illustrative identifiers

```json
{
  "project": "ha.k3s-0123456789abcdef0123456789abcdef",
  "state": "/var/lib/sbi/shop/state",
  "cluster": "11111111-1111-4111-8111-111111111111",
  "namespace": "production",
  "application": "shop",
  "uid": "22222222-2222-4222-8222-222222222222",
  "kubeconfig": "/etc/sbi/shop/kubeconfig",
  "system": "7400000000000000000",
  "serviceFile": "/etc/sbi/shop/pg_service.conf",
  "binDir": "/usr/lib/postgresql/17/bin",
  "repository": "/var/lib/sbi/shop/backups"
}
```

Use the kube-system namespace UID for cluster and the UID of the shop-functions Deployment for uid. Limit kubectl to get the kube-system namespace, read the project's deployments and source ConfigMaps, create immutable source ConfigMaps and patch only the functions deployment. Use a dedicated namespace. The service check reads the installation-owned shop-pg Deployment. A prepared server needs only project, state and the four PostgreSQL fields. Set the service name to source in pg_service.conf.

```sh
python3 -I -B scripts/k3s/project_worker.py /etc/sbi/shop/worker.json /run/sbi-projects
```

Set CLUSTER_PROJECT_SOCKETS to /run/sbi-projects and CLUSTER_PROJECT_GID to the numeric socket group ID. Include deploy/docker-compose.cluster-projects.yml in the existing Compose invocation. For a native Manager set CLUSTER_PROJECT_SOCKET_DIR directly. Manager never needs kubeconfig or PostgreSQL credentials.

Verify the project identity in GET /api/projects before testing writes. Check the Users directory, the Functions list and the backup history. Test an upload on a disposable project and verify the rollout in Infrastructure before sending traffic. Retain referenced immutable ConfigMaps for rollback. Check the backup receipt and test restoration separately in isolation. A successful receipt means pg_verifybackup passed, not that a restore has been tested. The worker keeps up to 50 status records and does not remove repository contents. An interrupted operation is marked failed on restart. Inspect the repository before retrying.

### V3 project capabilities

Keep `readOnly`, `independentApps` and `v3View` enabled on the bound worker. Grant individual capabilities only after checking the namespace UID, project ownership and RBAC. The Manager itself needs no Kubernetes API access.

* `runtimeWrite` enables versioned settings through `v3_manager_settings.py`. Install the shared schema from `deploy/local-workers/settings.py` as `v3_fields.py` alongside the worker. Re-read after HTTP 409. Database migrations, storage backend changes and key rotation require separate procedures.
* See [gateway and Worker limits](../docs/operations/stage4-gateway.md) before enabling a project-specific `workerBudget`. Install `v3_worker_limits.py` alongside the settings module.
* `functionWrite` enables project function releases. Use `dispatcherEnv` with the compatible dispatcher. `functionLogs` exposes recent invocation metadata from verified running pods. Clearing the Manager view advances a cutoff. It does not erase Kubernetes logs.
* `v3_manager_snapshot.py` supplies topology and metrics. Configure `runtimeServices` to reflect installed components. Use `v3_studio.py` for Studio and Meta with Nginx session checks. Forward loopback ports 18080 and 18092 using the same browser host. Keep the raw upstream port 18093 private.
* `backupSocket` delegates creation to the project-specific `v3_manager_backup@.service`. For V3 joint points, configure the [private backup bridge policy](../docs/operations/v3-joint-recovery.md) on the host. Keep keys, SQL, paths and recovery destinations outside the Web process. Verify the backup separately from a restore and copy it off-host for disaster recovery.
* `v3_analytics.py` renders experimental single-node resources at zero replicas. Logflare 1.14.2 exceeded 384 MiB at startup on TestServer. Keep this disabled pending capacity and ingestion validation. The separate database volume persists at zero replicas. No application log forwarding is enabled by the manifest.

### Isolated V3 credential operations

These services are opt-in for a verified single writer. They must run independently of Manager and the public gateway. Do not connect them to a migrated writer or reuse the original bootstrap Secret to redeploy a rotated workload.

1. Install the Python modules in `/opt/sbi/scripts/k3s` and the corresponding service and timer units. The project worker also imports `v3_rotation.py`, `v3_auth_keys.py` and `v3_dispatcher.py`. The signing executor requires Python cryptography. Install the pinned `internal/contracts/social-audit.sql` beside the backup service for the aggregate login report.
2. With the project binding in `/etc/sbi/manager/binding`, run `v3_rotation_rbac.py PROJECT --install` as the installation identity. Enable `v3_rotation_refresh@PROJECT.timer` and check its service logs. This issues separate one-hour ServiceAccount credentials. Both accounts can get and create Secrets in the project namespace. Only the database account can exec into the verified PG pod. The refresh job follows its controlled replacement.
3. Verify the writer and PgBouncer settings with `v3_database_probe.py`. For signing, install the managed Nginx inclusion point with `v3_auth_gateway.install()` on the supported private configuration file after backing it up. Apply the V3 dispatcher upgrade before enabling key migration. Confirm the original API challenge and the authenticated request path.
4. Enable `v3_rotation@PROJECT` and `v3_auth_keys@PROJECT`. Set worker `rotationSocket` and `authKeysSocket` to `/run/sbi-rotation-PROJECT/control.sock` and `/run/sbi-auth-keys-PROJECT/control.sock` respectively. Keep the state directories private. A queued operation is not a successful rollout. Inspect the journal status in the matching service state directory and verify clients before removing any historical credentials.
5. Rehearse on a disposable project first. Signing changes invalidate older asymmetric sessions after the overlap window. Database password changes affect Studio and Realtime and may interrupt reconnects. Retain the original backup and all referenced immutable Secrets. Never restore only a journal or only a credential without reconciling the database and consumers.

The login report covers explicitly attributed social audit events for the last 30 days. A zero-row report is valid. The provider configuration API alone does not establish a working public OAuth callback or a consent page. PostgreSQL restart settings, immutable pool configuration, external certificates and moving data to a new bucket require separate maintenance.
