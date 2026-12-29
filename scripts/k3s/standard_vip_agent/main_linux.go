// Standalone L2 announcement agent. A kernel address never survives a crashed process.
package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"syscall"
	"time"
)

const secrets = "/var/run/secrets/kubernetes.io/serviceaccount/"
const leaseSeconds = 12

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
func read(file string) string { b, e := os.ReadFile(secrets + file); must(e); return string(b) }
func env(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatal(key)
	}
	return v
}

func nic(node, vip net.IP) *net.Interface {
	all, err := net.Interfaces()
	must(err)
	for i := range all {
		n := &all[i]
		if len(n.HardwareAddr) != 6 || n.Flags&net.FlagUp == 0 {
			continue
		}
		addresses, err := n.Addrs()
		must(err)
		for _, addr := range addresses {
			network, ok := addr.(*net.IPNet)
			if ok && network.IP.Equal(node) && network.Contains(vip) {
				return n
			}
		}
	}
	log.Fatal("VIP is not on the bound node subnet")
	return nil
}

func announce(fd int, n *net.Interface, vip net.IP, peer net.HardwareAddr, target net.IP, reply bool) error {
	var addr syscall.SockaddrLinklayer
	addr.Ifindex = n.Index
	addr.Halen = 6
	copy(addr.Addr[:], peer)
	frame := make([]byte, 42)
	copy(frame, peer)
	copy(frame[6:], n.HardwareAddr)
	copy(frame[12:], []byte{8, 6, 0, 1, 8, 0, 6, 4, 0, 1})
	if reply {
		frame[21] = 2
		copy(frame[32:], peer)
	}
	copy(frame[22:], n.HardwareAddr)
	copy(frame[28:], vip)
	copy(frame[38:], target)
	return syscall.Sendto(fd, frame, 0, &addr)
}

var start = time.Now()
var until atomic.Int64

func live() bool { return time.Since(start).Nanoseconds() < until.Load() }
func answer(fd int, n *net.Interface, vip net.IP) {
	buf := make([]byte, 2048)
	for {
		size, _, err := syscall.Recvfrom(fd, buf, 0)
		if err == syscall.EINTR {
			continue
		}
		must(err)
		if size >= 42 && bytes.Equal(buf[12:22], []byte{8, 6, 0, 1, 8, 0, 6, 4, 0, 1}) &&
			bytes.Equal(buf[38:42], vip) && bytes.Equal(buf[6:12], buf[22:28]) && live() {
			must(announce(fd, n, vip, buf[22:28], buf[28:32], true))
		}
	}
}

type lease struct {
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
		Version     string            `json:"resourceVersion"`
		UID         string            `json:"uid"`
	} `json:"metadata"`
	Spec struct {
		Holder   string `json:"holderIdentity"`
		Duration int    `json:"leaseDurationSeconds"`
	} `json:"spec"`
}
type agent struct {
	api, owner, uid, version string
	observed                 time.Time
	client                   *http.Client
}

func (a *agent) exchange(method string, body []byte) (l lease, ok bool) {
	r, err := http.NewRequest(method, a.api, bytes.NewReader(body))
	if err != nil {
		return
	}
	r.Header.Set("Authorization", "Bearer "+read("token"))
	if method == "PATCH" {
		r.Header.Set("Content-Type", "application/merge-patch+json")
	}
	resp, err := a.client.Do(r)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	ok = resp.StatusCode == 200 && json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&l) == nil && l.Metadata.UID == a.uid && l.Spec.Duration == leaseSeconds
	return
}

// Only an unchanged Lease observed for its whole duration can be taken over.
// Neither remote timestamps nor the local wall clock decide lease ownership.
const handoff = "supabase-manager.io/entry-yield"

func (a *agent) renew(healthy, preferred bool) bool {
	l, ok := a.exchange("GET", nil)
	if !ok || l.Metadata.Version == "" {
		return false
	}
	if a.version != l.Metadata.Version {
		a.version = l.Metadata.Version
		a.observed = time.Now()
	}
	owner := a.owner
	holder := l.Spec.Holder
	age := time.Since(a.observed)
	meta := map[string]any{"resourceVersion": a.version, "uid": a.uid}
	yield := l.Metadata.Annotations[handoff]
	// A healthy proxy on C alone cannot prove that C's announcer is alive.
	// C requests a handoff once per holder. A dead C cannot renew the request.
	if !healthy || (!preferred && holder == owner && yield == owner) {
		until.Store(0)
		if holder != owner {
			return false
		}
		owner = ""
	} else if holder != "" && holder != owner && age < leaseSeconds*time.Second {
		if preferred && yield != holder {
			meta["annotations"] = map[string]any{handoff: holder}
			patch, _ := json.Marshal(map[string]any{"metadata": meta})
			a.exchange("PATCH", patch)
		}
		return false
	} else if !preferred && holder == "" && age < 3*time.Second {
		return false
	}
	if yield != "" && (owner == "" || holder != owner) {
		meta["annotations"] = map[string]any{handoff: nil}
	}
	patch, _ := json.Marshal(map[string]any{"metadata": meta, "spec": map[string]string{"holderIdentity": owner, "renewTime": time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")}})
	next, ok := a.exchange("PATCH", patch)
	return healthy && owner != "" && ok && next.Spec.Holder == a.owner
}

var check = &http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func ready(ip string) bool {
	r, e := check.Get("http://" + ip + ":8404/ready")
	if e != nil {
		return false
	}
	defer r.Body.Close()
	return r.StatusCode == 200
}
func main() {
	vip := net.ParseIP(env("VIP")).To4()
	n := nic(net.ParseIP(env("NODE_IP")), vip)
	var arp [2]byte
	binary.BigEndian.PutUint16(arp[:], syscall.ETH_P_ARP)
	proto := binary.NativeEndian.Uint16(arp[:])
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW, int(proto))
	must(err)
	must(syscall.Bind(fd, &syscall.SockaddrLinklayer{Protocol: proto, Ifindex: n.Index}))
	go answer(fd, n, vip)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(read("ca.crt"))) {
		log.Fatal("API CA")
	}
	a := agent{api: "https://" + env("KUBERNETES_SERVICE_HOST") + ":443/apis/coordination.k8s.io/v1/namespaces/" + read("namespace") + "/leases/" + env("LEASE"),
		client: &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}},
		owner:  fmt.Sprintf("%s/%s", env("NODE"), env("POD_UID")), uid: env("LEASE_UID")}
	broadcast := net.HardwareAddr{255, 255, 255, 255, 255, 255}
	for {
		healthy := ready(env("LOCAL_CHECK"))
		preferred := env("SLOT") == "c"
		tick := time.Since(start)
		if a.renew(healthy, preferred) {
			until.Store((tick + 6*time.Second).Nanoseconds())
			if live() {
				must(announce(fd, n, vip, broadcast, vip, false))
			}
		} else {
			until.Store(0)
		}
		time.Sleep(1500 * time.Millisecond)
	}
}
