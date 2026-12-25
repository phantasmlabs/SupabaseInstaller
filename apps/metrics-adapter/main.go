// One project per APIService. Envoy admin is loopback-only and read by its sidecar.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const group = "custom.metrics.k8s.io/v1beta1"
const creds = "/var/run/secrets/kubernetes.io/serviceaccount/"

var ns = os.Getenv("NAMESPACE")
var project = os.Getenv("PROJECT")
var roles = map[string]string{"sbi_rest_rps": "rest", "sbi_functions_active": "functions"}
var unavailable = errors.New("incomplete or conflicting sample")

type object = map[string]any
type resource struct {
	Metadata struct {
		Name, UID, DeletionTimestamp string
		Labels                       map[string]string
		OwnerReferences              []struct {
			Kind, UID  string
			Controller bool
		}
	}
	Status struct {
		PodIP      string
		Conditions []struct{ Type, Status string }
	}
}

func (r resource) owner(kind string) string {
	for _, o := range r.Metadata.OwnerReferences {
		if o.Controller && o.Kind == kind {
			return o.UID
		}
	}
	return ""
}

type upstream struct {
	Address struct {
		Socket struct {
			IP string `json:"address"`
		} `json:"socket_address"`
	}
	Stats []struct {
		Name  string
		Value json.Number
	}
}
type snapshot struct {
	At   time.Time
	Rows map[string][]object
}
type sampler struct {
	sync.RWMutex
	current snapshot
	prev    map[string]int64
	since   time.Time
	client  *http.Client
}

func read(path string) []byte {
	v, e := os.ReadFile(path)
	if e != nil {
		log.Fatal(e)
	}
	return v
}
func pool(path string) *x509.CertPool {
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(read(path)) {
		log.Fatal("missing CA")
	}
	return p
}
func (s *sampler) get(path string, out any) error {
	local := strings.HasPrefix(path, "http://127.0.0.1:")
	if !local {
		path = "https://" + net.JoinHostPort(os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT_HTTPS")) + path
	}
	req, err := http.NewRequest("GET", path, nil)
	if err != nil {
		return err
	}
	if !local {
		token, e := os.ReadFile(creds + "token")
		if e != nil {
			return e
		}
		req.Header.Set("Authorization", "Bearer "+string(token))
	}
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("sample HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}
func (s *sampler) sample() error {
	var pods, sets struct{ Items []resource }
	sel := "/" + ns + "/%s?labelSelector=" + url.QueryEscape("app.kubernetes.io/instance="+project+",app.kubernetes.io/managed-by=supabase-manager")
	if e := s.get(fmt.Sprintf("/apis/apps/v1/namespaces"+sel, "replicasets"), &sets); e != nil {
		return e
	}
	if e := s.get(fmt.Sprintf("/api/v1/namespaces"+sel, "pods"), &pods); e != nil {
		return e
	}
	var report struct {
		Clusters []struct {
			Name  string
			Hosts []upstream `json:"host_statuses"`
		} `json:"cluster_statuses"`
	}
	if e := s.get("http://127.0.0.1:9901/clusters?format=json", &report); e != nil {
		return e
	}
	now := time.Now().UTC()
	elapsed := now.Sub(s.since).Seconds()
	deps := map[string]string{}
	for _, rs := range sets.Items {
		if rs.Metadata.DeletionTimestamp == "" {
			deps[rs.Metadata.UID] = rs.owner("Deployment")
		}
	}
	next := snapshot{now, map[string][]object{}}
	counts := map[string]int64{}
	for metric, role := range roles {
		hosts := map[string]map[string]int64{}
		for _, c := range report.Clusters {
			if c.Name != role {
				continue
			}
			for _, h := range c.Hosts {
				ip := h.Address.Socket.IP
				if hosts[ip] != nil || net.ParseIP(ip) == nil {
					return unavailable
				}
				hosts[ip] = map[string]int64{}
				for _, v := range h.Stats {
					if v.Name == "rq_total" || v.Name == "rq_active" {
						// Envoy protobuf JSON omits a zero scalar, but the
						// named stat itself must still be present.
						if v.Value == "" {
							v.Value = "0"
						}
						n, e := v.Value.Int64()
						if e != nil || n < 0 {
							return unavailable
						}
						hosts[ip][v.Name] = n
					}
				}
			}
		}
		pin := os.Getenv(strings.ToUpper(role) + "_UID")
		var rows []object
		expected := 0
		for _, p := range pods.Items {
			m := p.Metadata
			if m.Labels["app.kubernetes.io/component"] != role {
				continue
			}
			if pin == "" || deps[p.owner("ReplicaSet")] != pin || m.UID == "" {
				return unavailable
			}
			ready := false
			for _, c := range p.Status.Conditions {
				if c.Type == "Ready" && c.Status == "True" {
					ready = true
				}
			}
			if !ready || m.DeletionTimestamp != "" {
				continue
			}
			expected++
			stats := hosts[p.Status.PodIP]
			delete(hosts, p.Status.PodIP)
			active, ok := stats["rq_active"]
			total, found := stats["rq_total"]
			if !ok || !found {
				continue
			}
			value := strconv.FormatInt(active, 10)
			if role == "rest" {
				counts[m.UID] = total
				before, has := s.prev[m.UID]
				if !has || elapsed < 1 || elapsed > 15 || before > total {
					continue
				}
				value = fmt.Sprintf("%.0fm", math.Ceil(float64(total-before)*1000/elapsed))
			}
			rows = append(rows, object{"describedObject": object{"apiVersion": "v1", "kind": "Pod", "namespace": ns, "name": m.Name, "uid": m.UID}, "metricName": metric, "timestamp": now.Format(time.RFC3339Nano), "value": value})
		}
		if len(hosts) == 0 && len(rows) > 0 && len(rows) == expected {
			next.Rows[metric] = rows
		}
	}
	s.prev = counts
	s.since = now
	s.Lock()
	s.current = next
	s.Unlock()
	return nil
}
func (s *sampler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.WriteHeader(405)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	base := "/apis/" + group
	if r.URL.Path == base || r.URL.Path == base+"/" {
		var resources []object
		for metric := range roles {
			resources = append(resources, object{"name": "pods/" + metric, "namespaced": true, "kind": "MetricValueList", "verbs": []string{"get"}})
		}
		json.NewEncoder(w).Encode(object{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": group, "resources": resources})
		return
	}
	prefix := base + "/namespaces/" + ns + "/pods/*/"
	metric := strings.TrimPrefix(r.URL.Path, prefix)
	if metric == r.URL.Path || roles[metric] == "" || r.URL.Query().Get("metricLabelSelector") != "" {
		http.NotFound(w, r)
		return
	}
	required := map[string]bool{"app.kubernetes.io/instance=" + project: true, "app.kubernetes.io/managed-by=supabase-manager": true, "app.kubernetes.io/component=" + roles[metric]: true}
	for _, term := range strings.Split(r.URL.Query().Get("labelSelector"), ",") {
		if !required[term] {
			w.WriteHeader(400)
			return
		}
		delete(required, term)
	}
	if len(required) != 0 {
		w.WriteHeader(400)
		return
	}
	s.RLock()
	snap := s.current
	s.RUnlock()
	if time.Since(snap.At) > 12*time.Second || len(snap.Rows[metric]) == 0 {
		w.WriteHeader(503)
		return
	}
	json.NewEncoder(w).Encode(object{"kind": "MetricValueList", "apiVersion": group, "metadata": object{}, "items": snap.Rows[metric]})
}
func main() {
	s := &sampler{client: &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool(creds + "ca.crt"), MinVersion: tls.VersionTLS12}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	go func() {
		for {
			if err := s.sample(); err != nil {
				s.Lock()
				s.current = snapshot{}
				s.Unlock()
				log.Print(err)
			}
			time.Sleep(4 * time.Second)
		}
	}()
	server := http.Server{Addr: ":8443", Handler: s, ReadTimeout: 6 * time.Second, WriteTimeout: 6 * time.Second, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool("/cert/proxy.crt"), VerifyConnection: func(c tls.ConnectionState) error {
		if c.PeerCertificates[0].Subject.CommonName != os.Getenv("PROXY_CN") {
			return unavailable
		}
		return nil
	}}}
	log.Fatal(server.ListenAndServeTLS("/cert/tls.crt", "/cert/tls.key"))
}
