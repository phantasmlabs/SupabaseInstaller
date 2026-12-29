import json
import unittest

import metrics
import workloads


class MetricTests(unittest.TestCase):
    def setUp(self):
        manifest = metrics.render("shop-ns", "shop")
        self.items = {(item["kind"], item["metadata"]["name"]): item for item in manifest["items"]}
        self.assertEqual(len(self.items), len(manifest["items"]))

    def test_private_services_and_identity(self):
        labels = metrics.selector("shop")
        self.assertEqual(self.items["Deployment", "shop-meter"]["spec"]["selector"]["matchLabels"], labels)
        original = workloads.render("shop-ns", "shop", "db")
        for service in original["items"]:
            if service["kind"] != "Service":
                continue
            backend = self.items["Service", service["metadata"]["name"] + "-pods"]["spec"]
            self.assertEqual(backend["selector"], service["spec"]["selector"])
            self.assertNotEqual(labels, backend["selector"])
            self.assertEqual(backend["clusterIP"], "None")
            port = service["spec"]["ports"][0]["port"]
            self.assertEqual(port, backend["ports"][0]["targetPort"])
        for (kind, name), obj in self.items.items():
            self.assertEqual(obj["metadata"]["namespace"], "shop-ns")
            if kind == "Service":
                self.assertEqual(obj["spec"]["type"], "ClusterIP")
            if kind == "Deployment":
                pod = obj["spec"]["template"]["spec"]
                self.assertFalse(pod["automountServiceAccountToken"])
                self.assertEqual(pod["containers"][0]["imagePullPolicy"], "Never")
        self.assertEqual(metrics.address("shop-ns", "shop"), "http://shop-prometheus.shop-ns.svc:9090")

    def test_scrape_and_admin_isolation(self):
        config = json.loads(self.items["ConfigMap", "shop-meter"]["data"]["envoy.yaml"])
        self.assertEqual(config["admin"]["address"]["socket_address"]["address"], "127.0.0.1")
        static = config["static_resources"]
        def routes(listener):
            typed = listener["filter_chains"][0]["filters"][0]["typed_config"]
            return typed["route_config"]["virtual_hosts"][0]["routes"]
        by_name = {obj["name"]: routes(obj) for obj in static["listeners"]}
        scrape, denied = by_name["scrape"]
        self.assertEqual(scrape["match"]["path"], "/stats/prometheus")
        self.assertEqual(scrape["match"]["headers"][0]["string_match"]["exact"], "GET")
        self.assertEqual(denied["direct_response"]["status"], 404)
        health, business = by_name["functions"]
        self.assertEqual(health["match"], {"path": "/health"})
        self.assertEqual(health["route"]["cluster"], "health")
        self.assertEqual(business["route"]["cluster"], "functions")
        self.assertEqual(by_name["rest"][0]["route"]["cluster"], "rest")
        for upstream in static["clusters"]:
            if upstream["name"] == "admin":
                continue
            self.assertEqual(upstream["type"], "STRICT_DNS")
            self.assertIn("-pods.shop-ns.svc.cluster.local", json.dumps(upstream))

    def test_empty_telemetry_is_not_idle(self):
        prom = json.loads(self.items["ConfigMap", "shop-prometheus"]["data"]["prometheus.yml"])
        job = prom["scrape_configs"][0]
        self.assertEqual(job["dns_sd_configs"][0]["names"], ["shop-meter.shop-ns.svc.cluster.local"])
        count = self.items["Deployment", "shop-meter"]["spec"]["replicas"]
        for component in ("rest", "functions"):
            query = metrics.query("shop", component)
            self.assertIn('job="' + job["job_name"] + '"', query)
            self.assertIn('envoy_cluster_name="' + component + '"', query)
            self.assertIn('sum(rate(', query)
            self.assertIn('sum(up{', query)
            self.assertIn('== ' + str(count), query)
            self.assertIn('time() - min(timestamp(', query)
            self.assertNotIn('or vector(0)', query)

    def test_name_boundaries_and_query_injection(self):
        for obj in metrics.render("a", "s" * 43)["items"]:
            self.assertLessEqual(len(obj["metadata"]["name"]), 63)
        for name in ("shop.ns", 'x"} or vector(0)', "A", "a" * 44):
            with self.assertRaises(ValueError):
                metrics.query(name, "rest")
        with self.assertRaises(ValueError):
            metrics.query("shop", "admin")
        with self.assertRaises(ValueError):
            metrics.address("shop/ns", "shop")


if __name__ == "__main__":
    unittest.main()
