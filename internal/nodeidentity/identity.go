// Package nodeidentity implements the private, pairwise trust between a
// Manager and an Agent. Each peer holds its own key and pins the other leaf.
package nodeidentity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"time"
)

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
var ErrIdentity = errors.New("invalid node identity")

func ValidName(name string) bool { return namePattern.MatchString(name) }
func PrivateAddress(address string) (netip.AddrPort, error) {
	addr, err := netip.ParseAddrPort(address)
	if err != nil || addr.String() != address || addr.Port() == 0 || !addr.Addr().IsPrivate() || addr.Addr().Is4In6() || addr.Addr().Zone() != "" {
		return netip.AddrPort{}, ErrIdentity
	}
	return addr, nil
}

type KeyPair struct {
	Certificate []byte `json:"certificate"`
	Seed        []byte `json:"seed"`
}

type Enrollment struct {
	NodeID      string `json:"nodeId"`
	Generation  int64  `json:"generation"`
	Token       string `json:"token"`
	Certificate []byte `json:"certificate"`
	Proof       []byte `json:"proof"`
}
type Grant struct {
	NodeID             string `json:"nodeId"`
	Generation         int64  `json:"generation"`
	ManagerCertificate []byte `json:"managerCertificate"`
}
type Heartbeat struct {
	NodeID       string   `json:"nodeId"`
	Generation   int64    `json:"generation"`
	Capabilities []string `json:"capabilities"`
}

const (
	HeartbeatPath  = "/internal/v1/node/heartbeat"
	HAPreparePath  = "/internal/v1/node/ha/prepare"
	HAStagePath    = "/internal/v1/node/ha/stage"
	ResourcesPath  = "/internal/v1/host/resources"
	PortPath       = "/internal/v1/host/ports/"
	EnrollmentPath = "/api/node-enrollment"
)

func Fingerprint(cert []byte) string { return fmt.Sprintf("%x", sha256.Sum256(cert)) }
func ValidFingerprint(value string) bool {
	b, err := hex.DecodeString(value)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == value
}

func NewAgent(id, address string, now time.Time) (KeyPair, error) {
	addr, err := PrivateAddress(address)
	if err != nil || !ValidName(id) || id == "local" {
		return KeyPair{}, ErrIdentity
	}
	return generate("agent:"+id, x509.ExtKeyUsageServerAuth, addr, now)
}
func NewManager(id string, generation int64, now time.Time) (KeyPair, error) {
	if !ValidName(id) || id == "local" || generation < 1 {
		return KeyPair{}, ErrIdentity
	}
	return generate(fmt.Sprintf("manager:%s:%d", id, generation), x509.ExtKeyUsageClientAuth, netip.AddrPort{}, now)
}
func generate(subject string, usage x509.ExtKeyUsage, endpoint netip.AddrPort, now time.Time) (KeyPair, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return KeyPair{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return KeyPair{}, err
	}
	cert := &x509.Certificate{
		SerialNumber: serial.Add(serial, big.NewInt(1)), Subject: pkix.Name{CommonName: subject},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, BasicConstraintsValid: true,
	}
	if endpoint.IsValid() {
		cert.IPAddresses = []net.IP{net.IP(endpoint.Addr().AsSlice())}
		// IP SAN secures the TLS connection. The URI also binds the port to the
		// fingerprint an administrator approves during registration.
		cert.URIs = []*url.URL{{Scheme: "https", Host: endpoint.String()}}
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, public, private)
	if err != nil {
		return KeyPair{}, err
	}
	return KeyPair{Certificate: der, Seed: private.Seed()}, nil
}

func verify(der []byte, subject string, usage x509.ExtKeyUsage, now time.Time) (*x509.Certificate, error) {
	cert, err := x509.ParseCertificate(der)
	if err != nil || cert.Subject.CommonName != subject || cert.IsCA || cert.PublicKeyAlgorithm != x509.Ed25519 ||
		len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != usage || cert.KeyUsage != x509.KeyUsageDigitalSignature ||
		now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) || cert.NotAfter.After(now.Add(366*24*time.Hour)) ||
		cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) != nil {
		return nil, ErrIdentity
	}
	return cert, nil
}

func agentCertificate(der []byte, id, address string, now time.Time) (*x509.Certificate, error) {
	addr, err := PrivateAddress(address)
	if err != nil || !ValidName(id) || id == "local" {
		return nil, ErrIdentity
	}
	cert, err := verify(der, "agent:"+id, x509.ExtKeyUsageServerAuth, now)
	if err != nil || len(cert.IPAddresses) != 1 || cert.VerifyHostname(addr.Addr().String()) != nil ||
		len(cert.URIs) != 1 || cert.URIs[0].String() != "https://"+address {
		return nil, ErrIdentity
	}
	return cert, nil
}

func (p KeyPair) ValidateAgent(id, address string, now time.Time) error {
	cert, err := agentCertificate(p.Certificate, id, address, now)
	if err != nil {
		return err
	}
	_, err = p.certificate(cert)
	return err
}

func (p KeyPair) certificate(cert *x509.Certificate) (tls.Certificate, error) {
	if len(p.Seed) != ed25519.SeedSize {
		return tls.Certificate{}, ErrIdentity
	}
	key := ed25519.NewKeyFromSeed(p.Seed)
	if !key.Public().(ed25519.PublicKey).Equal(cert.PublicKey) {
		return tls.Certificate{}, ErrIdentity
	}
	return tls.Certificate{PrivateKey: key, Certificate: [][]byte{p.Certificate}, Leaf: cert}, nil
}

func (e Enrollment) challenge() []byte {
	return []byte(fmt.Sprintf("supabase-manager/node-enrollment/v1\n%s\n%d\n%s\n%x", e.NodeID, e.Generation, Fingerprint(e.Certificate), sha256.Sum256([]byte(e.Token))))
}
func (p KeyPair) Enroll(id string, generation int64, token string) (Enrollment, error) {
	if len(p.Seed) != ed25519.SeedSize || generation <= 0 || token == "" {
		return Enrollment{}, ErrIdentity
	}
	e := Enrollment{NodeID: id, Generation: generation, Token: token, Certificate: p.Certificate}
	e.Proof = ed25519.Sign(ed25519.NewKeyFromSeed(p.Seed), e.challenge())
	return e, nil
}
func (e Enrollment) Verify(address, fingerprint string, now time.Time) error {
	if e.Generation <= 0 || e.Token == "" || len(e.Certificate) > 4096 || Fingerprint(e.Certificate) != fingerprint {
		return ErrIdentity
	}
	cert, err := agentCertificate(e.Certificate, e.NodeID, address, now)
	if err != nil || !ed25519.Verify(cert.PublicKey.(ed25519.PublicKey), e.challenge(), e.Proof) {
		return ErrIdentity
	}
	return nil
}

// TLS uses normal chain, time, usage and IP verification as well as exact
// leaf matching. No ambient public roots or shared cluster credentials.
func PeerTLS(id, address string, generation int64, local KeyPair, peer []byte, server bool, now time.Time) (*tls.Config, error) {
	if generation < 1 {
		return nil, ErrIdentity
	}
	clientDER, agentDER := local.Certificate, peer
	if server {
		clientDER, agentDER = peer, local.Certificate
	}
	agent, err := agentCertificate(agentDER, id, address, now)
	if err != nil {
		return nil, err
	}
	manager, err := verify(clientDER, fmt.Sprintf("manager:%s:%d", id, generation), x509.ExtKeyUsageClientAuth, now)
	if err != nil {
		return nil, err
	}
	self, remote := manager, agent
	if server {
		self, remote = agent, manager
	}
	identity, err := local.certificate(self)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(remote)
	config := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{identity}, SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 1 || !bytes.Equal(state.PeerCertificates[0].Raw, remote.Raw) {
				return ErrIdentity
			}
			return nil
		},
	}
	if server {
		config.ClientAuth = tls.RequireAndVerifyClientCert
		config.ClientCAs = pool
	} else {
		config.RootCAs = pool
		config.ServerName = agent.IPAddresses[0].String()
	}
	return config, nil
}
