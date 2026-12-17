"""Opt-in, per-release Envoy business counters and private Prometheus for KEDA."""
import json
import re

ENVOY = "envoyproxy/envoy:v1.39.6"
PROMETHEUS = "prom/prometheus:v3.5.0"
PORTS = {"rest": 3000, "functions": 9000}
METERS = 2
LABEL = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"


def _validate(namespace, name):
    if not (re.fullmatch(LABEL, namespace) and re.fullmatch(LABEL, name)
            and name[0].isalpha() and len(name) <= 43):
        raise ValueError("invalid K3s workload identity")


def _labels(name, component):
    return {"app.kubernetes.io/instance": name, "app.kubernetes.io/component": component,
            "app.kubernetes.io/managed-by": "supabase-manager"}


def selector(name):
    _validate("default", name)
    return _labels(name, "meter")


def address(namespace, name):
    _validate(namespace, name)
    return f"http://{name}-prometheus.{namespace}.svc:9090"


def query(name, component):
    _validate("default", name)
    if component not in PORTS:
        raise ValueError("unsupported metric")
    job = f'job="{name}-meter"'
    metric = f'envoy_cluster_upstream_rq_total{{{job},envoy_cluster_name="{component}"}}'
    up = f'up{{{job}}}'
    # Only compute a signal if all proxies have a fresh sample and enough
    # history. A stopped scrape must not look like zero incoming traffic.
    rates = f'rate({metric}[30s])'
    return (f'sum({rates}) and (count({rates}) == {METERS}) '
            f'and (sum({up}) == {METERS}) and (count({up}) == {METERS}) '
            f'and (time() - min(timestamp({metric})) < 12)')


def _addr(host, port):
    return {"socket_address": {"address": host, "port_value": port}}


def _cluster(name, host, port):
    address = _addr(host, port)
    result = {"name": name, "type": "STATIC", "connect_timeout": "2s", "lb_policy": "ROUND_ROBIN",
              "load_assignment": {"cluster_name": name, "endpoints": [
                  {"lb_endpoints": [{"endpoint": {"address": address}}]}]}}
    if host != "127.0.0.1":
        result.update(type="STRICT_DNS", dns_lookup_family="V4_ONLY", dns_refresh_rate="2s",
                      dns_failure_refresh_rate={"base_interval": "1s", "max_interval": "3s"})
    return result


def _listener(name, port, routes):
    manager = {"@type": "type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager",
               "stat_prefix": name, "codec_type": "AUTO", "use_remote_address": True,
               "route_config": {"name": name, "virtual_hosts": [
                   {"name": name, "domains": ["*"], "routes": routes,
                    "request_headers_to_remove": ["x-envoy-retry-on", "x-envoy-max-retries",
                                                  "x-envoy-upstream-rq-timeout-ms"]}]},
               "http_filters": [{"name": "envoy.filters.http.router", "typed_config": {
                   "@type": "type.googleapis.com/envoy.extensions.filters.http.router.v3.Router"}}]}
    return {"name": name, "address": _addr("0.0.0.0", port), "filter_chains": [{"filters": [
        {"name": "envoy.filters.network.http_connection_manager", "typed_config": manager}]}]}


def _envoy(namespace, name):
    # Never publish the Envoy admin server itself. The scrape listener only
    # delegates GET /stats/prometheus to the loopback admin socket.
    listeners = [_listener("scrape", 9902, [
        {"match": {"path": "/stats/prometheus", "headers": [
            {"name": ":method", "string_match": {"exact": "GET"}}]},
         "route": {"cluster": "admin"}},
        {"match": {"prefix": "/"}, "direct_response": {"status": 404}}])]
    clusters = [_cluster("admin", "127.0.0.1", 9901)]
    for component, port in PORTS.items():
        host = f"{name}-{component}-pods.{namespace}.svc.cluster.local"
        clusters.append(_cluster(component, host, port))
        routes = []
        # REST probes target its separate admin port directly. /health on
        # the REST API can be a real table; only Edge reserves this path.
        if component == "functions":
            clusters.append(_cluster("health", host, port))
            routes.append({"match": {"path": "/health"}, "route": {"cluster": "health"}})
        routes.append({"match": {"prefix": "/"}, "route": {"cluster": component, "timeout": "0s"}})
        listeners.append(_listener(component, port, routes))
    return {"admin": {"address": _addr("127.0.0.1", 9901)},
            "static_resources": {"listeners": listeners, "clusters": clusters}}


def _prometheus(namespace, name):
    return {"global": {"scrape_interval": "3s", "scrape_timeout": "2s"},
            "scrape_configs": [{
                "job_name": name + "-meter", "metrics_path": "/stats/prometheus",
                "dns_sd_configs": [{"names": [f"{name}-meter.{namespace}.svc.cluster.local"],
                                    "type": "A", "port": 9902, "refresh_interval": "3s"}],
                "metric_relabel_configs": [{"source_labels": ["__name__"], "action": "keep",
                                            "regex": "envoy_cluster_upstream_rq_total"}]}]}


def _meta(ns, name, role):
    return {"name": name + "-" + role, "namespace": ns, "labels": _labels(name, role)}


def _service(ns, name, role, port, backend, headless=True):
    spec = {"type": "ClusterIP", "selector": _labels(name, backend),
            "ports": [{"name": "http", "port": port, "targetPort": port}]}
    if headless:
        spec["clusterIP"] = "None"
    return {"apiVersion": "v1", "kind": "Service", "metadata": _meta(ns, name, role), "spec": spec}


def _deployment(ns, name, role):
    meter = role == "meter"
    labels = _labels(name, role)
    if meter:
        image = ENVOY
        command = ["/usr/local/bin/envoy", "--concurrency", "2", "-c", "/config/envoy.yaml",
                   "--log-level", "warning", "--disable-hot-restart"]
        ports = list(PORTS.values()) + [9902]
        probe = {"tcpSocket": {"port": 9902}}
    else:
        image = PROMETHEUS
        command = ["/bin/prometheus", "--config.file=/config/prometheus.yml",
                   "--storage.tsdb.path=/data", "--storage.tsdb.retention.time=1h",
                   "--storage.tsdb.retention.size=128MB", "--log.level=warn"]
        ports = [9090]
        probe = {"httpGet": {"port": 9090, "path": "/-/ready"}}
    container = {"name": role, "image": image, "imagePullPolicy": "Never", "command": command,
                 "ports": [{"containerPort": port} for port in ports],
                 "readinessProbe": dict(probe, periodSeconds=3, timeoutSeconds=2),
                 "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                                     "capabilities": {"drop": ["ALL"]}},
                 "resources": {"requests": {"cpu": "100m", "memory": "96Mi" if meter else "256Mi"}},
                 "volumeMounts": [{"name": "config", "mountPath": "/config", "readOnly": True}]}
    volumes = [{"name": "config", "configMap": {"name": name + "-" + role}}]
    if not meter:
        container["volumeMounts"].append({"name": "data", "mountPath": "/data"})
        volumes.append({"name": "data", "emptyDir": {"sizeLimit": "512Mi"}})
    pod = {"automountServiceAccountToken": False, "enableServiceLinks": False,
           "securityContext": {"runAsNonRoot": True, "runAsUser": 10001, "runAsGroup": 10001,
                               "fsGroup": 10001, "seccompProfile": {"type": "RuntimeDefault"}},
           "containers": [container], "volumes": volumes,
           "topologySpreadConstraints": [{"topologyKey": "kubernetes.io/hostname", "maxSkew": 1,
                                          "whenUnsatisfiable": "ScheduleAnyway",
                                          "labelSelector": {"matchLabels": labels}}]}
    return {"apiVersion": "apps/v1", "kind": "Deployment", "metadata": _meta(ns, name, role),
            "spec": {"replicas": METERS if meter else 1, "selector": {"matchLabels": labels},
                     "template": {"metadata": {"labels": labels}, "spec": pod}}}


def render(namespace, name):
    _validate(namespace, name)
    items = [_service(namespace, name, role + "-pods", port, role) for role, port in PORTS.items()]
    for role, port, filename, config in (
            ("meter", 9902, "envoy.yaml", _envoy(namespace, name)),
            ("prometheus", 9090, "prometheus.yml", _prometheus(namespace, name))):
        items.extend([{"apiVersion": "v1", "kind": "ConfigMap", "metadata": _meta(namespace, name, role),
                       "immutable": True, "data": {filename: json.dumps(config, separators=(",", ":"))}},
                      _service(namespace, name, role, port, role, role == "meter"),
                      _deployment(namespace, name, role)])
    return {"apiVersion": "v1", "kind": "List", "items": items}
