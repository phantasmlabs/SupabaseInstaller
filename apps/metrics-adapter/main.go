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
	Spec struct {
		NodeName   string
		Containers []struct {
			Name      string
			Resources struct{ Requests struct{ CPU string } }
		}
	}
	Metadata struct {
		Namespace                    string
		CreationTimestamp            time.Time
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
	var parent string
	for _, o := range r.Metadata.OwnerReferences {
		if o.Controller {
			if o.Kind != kind || o.UID == "" || parent != "" {
				return ""
			}
			parent = o.UID
		}
	}
	return parent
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
	Pressure map[string]inputs
	At       time.Time
	Rows     map[string][]object
}
type sampler struct {
	sync.RWMutex
	current       snapshot
	prev          map[string]int64
	since         time.Time
	client, peers *http.Client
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
func deploymentUID(role string) string { return os.Getenv(strings.ToUpper(role) + "_UID") }
func (s *sampler) sample() error {
	var pods, sets struct {
		Metadata struct{ Continue string }
		Items    []resource
	}
	sel := "/" + ns + "/%s?labelSelector=" + url.QueryEscape("app.kubernetes.io/instance="+project+",app.kubernetes.io/managed-by=supabase-manager")
	if e := s.get(fmt.Sprintf("/apis/apps/v1/namespaces"+sel, "replicasets"), &sets); e != nil {
		return e
	}
	if e := s.get(fmt.Sprintf("/api/v1/namespaces"+sel, "pods"), &pods); e != nil {
		return e
	}
	if pods.Metadata.Continue != "" || sets.Metadata.Continue != "" {
		return unavailable
	}
	now := time.Now().UTC()
	elapsed := now.Sub(s.since).Seconds()
	deps := map[string]string{}
	for _, rs := range sets.Items {
		if rs.Metadata.DeletionTimestamp == "" {
			deps[rs.Metadata.UID] = rs.owner("Deployment")
		}
	}
	reports, err := s.reports(pods.Items, deps)
	if err != nil {
		return err
	}
	next := snapshot{At: now, Rows: map[string][]object{}}
	counts := map[string]int64{}
	for metric, role := range roles {
		pin := deploymentUID(role)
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
			if !p.ready() {
				continue
			}
			expected++
			value, ok := s.combine(reports, role, m.UID, p.Status.PodIP, elapsed, counts)
			if !ok {
				continue
			}
			rows = append(rows, object{"describedObject": object{"apiVersion": "v1", "kind": "Pod", "namespace": ns, "name": m.Name, "uid": m.UID}, "metricName": metric, "timestamp": now.Format(time.RFC3339Nano), "value": value})
		}
		complete := true
		for _, report := range reports {
			if len(report.Hosts[role]) != expected {
				complete = false
			}
		}
		if complete && len(rows) > 0 && len(rows) == expected {
			next.Rows[metric] = rows
		}
	}
	next.Pressure = s.pressureInputs(pods.Items, next)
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
		for metric := range pressureRoles {
			resources = append(resources, object{"name": "pods/" + metric, "namespaced": true, "kind": "MetricValueList", "verbs": []string{"get"}})
		}
		json.NewEncoder(w).Encode(object{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": group, "resources": resources})
		return
	}
	prefix := base + "/namespaces/" + ns + "/pods/*/"
	metric := strings.TrimPrefix(r.URL.Path, prefix)
	query := r.URL.Query()
	role, composite := pressureRoles[metric]
	if !composite {
		role = roles[metric]
	}
	if metric == r.URL.Path || role == "" || !composite && query.Get("metricLabelSelector") != "" {
		http.NotFound(w, r)
		return
	}
	if len(query["labelSelector"]) != 1 || len(query["metricLabelSelector"]) > 1 {
		w.WriteHeader(400)
		return
	}
	required := map[string]bool{"app.kubernetes.io/instance=" + project: true, "app.kubernetes.io/managed-by=supabase-manager": true, "app.kubernetes.io/component=" + role: true}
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
	rows := snap.Rows[metric]
	if composite {
		cpu, demand, ok := pressureSelector(query.Get("metricLabelSelector"))
		if !ok {
			w.WriteHeader(400)
			return
		}
		rows = snap.Pressure[role].metric(metric, cpu, demand, time.Now())
	}
	if time.Since(snap.At) > 12*time.Second || time.Until(snap.At) > 5*time.Second || len(rows) == 0 {
		w.WriteHeader(503)
		return
	}
	json.NewEncoder(w).Encode(object{"kind": "MetricValueList", "apiVersion": group, "metadata": object{}, "items": rows})
}
func (s *sampler) combine(reports []report, role, uid, ip string, elapsed float64, counts map[string]int64) (string, bool) {
	var value int64
	valid := true
	for _, r := range reports {
		item, ok := r.Hosts[role][ip]
		if !ok || item.Total < 0 || item.Active < 0 {
			return "", false
		}
		if role == "functions" {
			if item.Active > math.MaxInt64-value {
				return "", false
			}
			value += item.Active
			continue
		}
		// Never subtract one proxy's counter from a different incarnation.
		key := r.UID + "/" + uid
		counts[key] = item.Total
		before, found := s.prev[key]
		if !found || elapsed < 1 || elapsed > 15 || before > item.Total {
			valid = false
			continue
		}
		if item.Total-before > math.MaxInt64-value {
			return "", false
		}
		value += item.Total - before
	}
	if !valid || len(reports) == 0 || value < 0 {
		return "", false
	}
	if role == "rest" {
		return fmt.Sprintf("%.0fm", math.Ceil(float64(value)*1000/elapsed)), true
	}
	return strconv.FormatInt(value, 10), true
}
func main() {
	if len(os.Args) == 2 && os.Args[1] == "probe" {
		if probe() != nil {
			os.Exit(1)
		}
		return
	}
	s := &sampler{client: &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool(creds + "ca.crt"), MinVersion: tls.VersionTLS12}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	peers := s.peerServer()
	peerSocket, err := net.Listen("tcp", peers.Addr)
	if err != nil {
		log.Fatal(err)
	}
	apiSocket, err := net.Listen("tcp", ":8443")
	if err != nil {
		log.Fatal(err)
	}
	go func() { log.Fatal(peers.ServeTLS(peerSocket, "", "")) }()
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
	log.Fatal(server.ServeTLS(apiSocket, "/cert/tls.crt", "/cert/tls.key"))
}
