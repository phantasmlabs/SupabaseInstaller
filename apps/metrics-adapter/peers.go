package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

// Each sidecar exposes only its own Envoy counters. The Kubernetes aggregation
// certificate authority does not authorize this endpoint, or vice versa.
type counters struct {
	Total  int64
	Active int64
}
type report struct {
	UID   string
	Hosts map[string]map[string]counters
}

func (s *sampler) local() (report, error) {
	var raw struct {
		Clusters []struct {
			Name  string
			Hosts []upstream `json:"host_statuses"`
		} `json:"cluster_statuses"`
	}
	if err := s.get("http://127.0.0.1:9901/clusters?format=json", &raw); err != nil {
		return report{}, err
	}
	result := report{os.Getenv("POD_UID"), map[string]map[string]counters{}}
	for _, c := range raw.Clusters {
		if c.Name != "rest" && c.Name != "functions" {
			continue
		}
		if result.Hosts[c.Name] != nil {
			return report{}, unavailable
		}
		hosts := map[string]counters{}
		for _, h := range c.Hosts {
			ip := h.Address.Socket.IP
			if _, exists := hosts[ip]; exists || net.ParseIP(ip) == nil {
				return report{}, unavailable
			}
			stats := map[string]int64{}
			for _, v := range h.Stats {
				if v.Name != "rq_total" && v.Name != "rq_active" {
					continue
				}
				// Envoy protobuf omits the value for a zero counter, never the stat name.
				if v.Value == "" {
					v.Value = "0"
				}
				n, e := v.Value.Int64()
				if _, duplicate := stats[v.Name]; duplicate || e != nil || n < 0 {
					return report{}, unavailable
				}
				stats[v.Name] = n
			}
			if len(stats) != 2 {
				return report{}, unavailable
			}
			hosts[ip] = counters{stats["rq_total"], stats["rq_active"]}
		}
		result.Hosts[c.Name] = hosts
	}
	if len(result.Hosts) != 2 {
		return report{}, unavailable
	}
	return result, nil
}

func (s *sampler) peer(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" || r.URL.Path != "/counters" {
		http.NotFound(w, r)
		return
	}
	sample, e := s.local()
	if e != nil {
		w.WriteHeader(503)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(sample)
}
func (s *sampler) peerServer() *http.Server {
	cert, e := tls.LoadX509KeyPair("/cert/tls.crt", "/cert/tls.key")
	if e != nil {
		log.Fatal(e)
	}
	// The per-installation self-signed certificate is the only allowed leaf.
	pinned := func(c tls.ConnectionState) error {
		if len(c.PeerCertificates) != 1 || !bytes.Equal(cert.Certificate[0], c.PeerCertificates[0].Raw) {
			return unavailable
		}
		return nil
	}
	trust := pool("/cert/tls.crt")
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, VerifyConnection: pinned}
	client := cfg.Clone()
	client.RootCAs = trust
	client.ServerName = project + "-demand." + ns + ".svc"
	s.peers = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{TLSClientConfig: client}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	cfg.ClientCAs = trust
	srv := http.Server{Addr: ":9443", Handler: http.HandlerFunc(s.peer), TLSConfig: cfg, ReadTimeout: 4 * time.Second, WriteTimeout: 4 * time.Second}
	return &srv
}

func (s *sampler) reports(pods []resource, deps map[string]string) ([]report, error) {
	self, pin := os.Getenv("POD_UID"), os.Getenv("METER_UID")
	if self == "" || pin == "" {
		return nil, unavailable
	}
	seen, ipSeen, nodes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var reports []report
	for _, p := range pods {
		m := p.Metadata
		if m.Labels["app.kubernetes.io/component"] != "demand" {
			continue
		}
		if m.UID == "" || deps[p.owner("ReplicaSet")] != pin {
			return nil, unavailable
		}
		if !p.ready() {
			continue
		}
		ip, node := p.Status.PodIP, p.Spec.NodeName
		if node == "" || nodes[node] || seen[m.UID] || ipSeen[ip] || net.ParseIP(ip) == nil {
			return nil, unavailable
		}
		seen[m.UID], ipSeen[ip], nodes[node] = true, true, true
		var row report
		if m.UID == self {
			var err error
			row, err = s.local()
			if err != nil {
				return nil, err
			}
		} else {
			res, err := s.peers.Get("https://" + net.JoinHostPort(ip, "9443") + "/counters")
			if err != nil {
				return nil, err
			}
			err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&row)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || row.UID != m.UID {
				return nil, unavailable
			}
		}
		reports = append(reports, row)
	}
	if !seen[self] || len(reports) > 2 {
		return nil, unavailable
	}
	return reports, nil
}

func (p resource) ready() bool {
	if p.Metadata.DeletionTimestamp != "" {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True"
		}
	}
	return false
}

func probe() error {
	client := http.Client{Timeout: time.Second}
	res, e := client.Get("http://127.0.0.1:9901/ready")
	if e != nil {
		return e
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return unavailable
	}
	// Both TLS listeners are bound at process startup. Never generate
	// unauthenticated TLS connections from a recurring kubelet probe.
	for _, port := range []int{3000, 9000} {
		c, e := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if e != nil {
			return e
		}
		c.Close()
	}
	return nil
}
