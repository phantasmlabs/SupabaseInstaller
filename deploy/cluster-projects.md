# Cluster project operations

Projects use one cluster deployment mode. Replication and autoscaling are independent capabilities of the same project. A metrics exporter or recovery report alone does not grant write access.

## Connect an existing installation

Use the existing cluster Manager with its node service enabled. For a Manager-prepared server the project ID is `ha.<server ID>`. For a Kubernetes installation it is `ha.k3s-<install operation>`. IDs use 32 lowercase hex digits. The Manager currently supports one bound Auth target per process. Do not substitute a display name or metrics label for the install operation.

* For Kubernetes, use `CLUSTER_PROJECT_BINDING_FILE` in the Manager environment. The existing `K3S_SOCIAL_BINDING_FILE` with a separate HTTPS `SOCIAL_GATEWAY_ORIGIN` also works. Set only one binding file. The directory, backups and function deployments do not require social login. The binding must match the install record, kube-system namespace UID, private Auth service address and service-role token file. Manager must reach the private Auth service on port 9999. Keep these files private. The social provider editor also needs its gateway.
* For a prepared server use the existing social HA deployment with `HA_SOCIAL_SERVER_ID` matching the prepared identity. The project routes reuse its verified Auth connection. The existing HA function version controls support rolling releases. ZIP selection for a stopped runtime takes effect at startup.
* For database backups use a dedicated private PostgreSQL 17 repository, owned by the worker account with mode 0700. Its existing private `.ha-repository` marker must contain the project ID **without** the leading `ha.`, a slash and the actual PostgreSQL system identifier. Verify this independently before use. For prepared servers the identifier must also match the backup policy. Configure the pinned source in the private pg_service.conf following scripts/migrate-ha-postgres.py. These physical backups contain sensitive data. Use encrypted storage. Object storage and function sources are outside their scope.

## Local worker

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
