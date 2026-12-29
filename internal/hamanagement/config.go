// Package hamanagement exposes a read-only, independently enrolled device
// adapter to one authenticated power witness.
package hamanagement

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/nodeidentity"
)

const devicePath = "/opt/supabase-ha-management/device"

var invalid = errors.New("invalid or changed HA management enrollment")
var scope = regexp.MustCompile("^sbi-ha-[a-f0-9]{32}$")

type document struct {
	Address      string                  `json:"address"`
	ClientSHA256 string                  `json:"clientSHA256"`
	Target       hapgprimary.PowerTarget `json:"target"`
	ExpiresAt    time.Time               `json:"expiresAt"`
}

type enrollment struct {
	document
	tls    *tls.Config
	verify func() error
}

func resource(s string) bool {
	return s != "" && len(s) <= 512 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\x00\r\n")
}

// Neither the adapter nor any ancestor may be replaced by the service UID.
// Its code and location come from the management host, never a remote request.
func deviceDigest(path string) ([32]byte, error) {
	var zero [32]byte
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return zero, invalid
	}
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		var st unix.Stat_t
		if unix.Lstat(p, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != 0 || st.Mode&0022 != 0 {
			return zero, invalid
		}
		if p == "/" {
			break
		}
	}
	fd, e := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if e != nil {
		return zero, invalid
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != 0 || st.Nlink != 1 || (st.Mode&07777 != 0755 && st.Mode&07777 != 0555) || st.Size < 1 || st.Size > 16<<20 {
		return zero, invalid
	}
	hash := sha256.New()
	n, e := io.Copy(hash, io.LimitReader(f, st.Size+1))
	if e != nil || n != st.Size {
		return zero, invalid
	}
	return [32]byte(hash.Sum(nil)), nil
}

type snapshot struct {
	inode  uint64
	device uint64
	sums   [4][32]byte
}

func read(dir string) (snapshot, [4][]byte, error) {
	var s snapshot
	var files [4][]byte
	fd, e := haagentfs.OpenRoot(dir)
	if e != nil {
		return s, files, invalid
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	names, e := haagentfs.Names(fd, len(files))
	if e != nil || len(names) != len(files) || unix.Fstat(fd, &st) != nil || int(st.Uid) != os.Geteuid() || st.Mode&07777 != 0700 {
		return s, files, invalid
	}
	s.inode, s.device = uint64(st.Ino), uint64(st.Dev)
	for i, name := range []string{"management.json", "management-server.crt", "management-client-ca.crt", "management-server.key"} {
		raw, e := haagentfs.ReadFile(fd, name, 65536)
		if e != nil || len(raw) == 0 {
			return s, files, invalid
		}
		files[i], s.sums[i] = raw, sha256.Sum256(raw)
	}
	return s, files, nil
}

func credentials(dir string) (*enrollment, error) {
	s, files, e := read(dir)
	defer clear(files[3])
	var d document
	if e != nil || json.Unmarshal(files[0], &d, json.RejectUnknownMembers(true)) != nil {
		return nil, invalid
	}
	addr, e := netip.ParseAddrPort(d.Address)
	prev := d.Target.Previous
	now := time.Now()
	if e != nil || addr.String() != d.Address || !addr.Addr().Is4() || !(addr.Addr().IsPrivate() || addr.Addr().IsLoopback()) || addr.Port() < 1024 || addr.Port() == 5432 ||
		!now.Before(d.ExpiresAt) || !resource(d.Target.Host) || !resource(d.Target.Volume) || !scope.MatchString(prev.Scope) || prev.ValidateHandoff(prev, nil, false) != nil {
		return nil, invalid
	}
	pair, e := tls.X509KeyPair(files[1], files[3])
	if e != nil || pair.Leaf == nil || pair.Leaf.IsCA || now.Before(pair.Leaf.NotBefore) || pair.Leaf.NotAfter.Before(d.ExpiresAt) {
		return nil, invalid
	}
	server := len(pair.Leaf.ExtKeyUsage) == 0
	for _, u := range pair.Leaf.ExtKeyUsage {
		server = server || u == x509.ExtKeyUsageServerAuth || u == x509.ExtKeyUsageAny
	}
	block, rest := pem.Decode(files[2])
	if !server || block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, invalid
	}
	root, e := x509.ParseCertificate(block.Bytes)
	if e != nil || !root.IsCA || !root.BasicConstraintsValid || now.Before(root.NotBefore) || root.NotAfter.Before(d.ExpiresAt) {
		return nil, invalid
	}
	pin, e := hex.DecodeString(d.ClientSHA256)
	if e != nil || !nodeidentity.ValidFingerprint(d.ClientSHA256) || len(pin) != 32 || [32]byte(pin) == [32]byte{} || [32]byte(pin) == sha256.Sum256(pair.Leaf.Raw) {
		return nil, invalid
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert, SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 || sha256.Sum256(state.PeerCertificates[0].Raw) != [32]byte(pin) || !time.Now().Before(d.ExpiresAt) {
				return invalid
			}
			return nil
		}}
	return &enrollment{d, cfg, func() error {
		next, files, e := read(dir)
		clear(files[3])
		if e != nil || s != next || !time.Now().Before(d.ExpiresAt) {
			return invalid
		}
		return nil
	}}, nil
}

func load(dir string) (*enrollment, error) {
	c, e := credentials(dir)
	if e != nil {
		return nil, e
	}
	original, e := deviceDigest(devicePath)
	if e != nil {
		return nil, e
	}
	check := c.verify
	c.verify = func() error {
		current, e := deviceDigest(devicePath)
		if e != nil || original != current {
			return invalid
		}
		return check()
	}
	return c, c.verify()
}

// Check validates the local enrollment without running any device query.
func Check(dir string) error { _, e := load(dir); return e }
