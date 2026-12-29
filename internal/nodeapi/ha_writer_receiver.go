package nodeapi

import (
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"net/netip"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/nodeidentity"
)

// Only the local operator can enable delivery. TLS material is separate
// from Manager enrollment and is never persisted in the writer history.
func grantReceiver(dir string, c WriterIngressConfig, writer netip.AddrPort) (*hapgprimary.WriterGrantPeer, error) {
	if len(c.GrantKey) != ed25519.PublicKeySize || !c.Listen.Is4() || c.GrantPort < 1024 || c.GrantPort == 5432 || c.GrantPort == writer.Port() || !nodeidentity.ValidFingerprint(c.GrantClientSHA256) {
		return nil, hapgprimary.ErrWriterIngress
	}
	fd, e := haagentfs.OpenRoot(dir)
	if e != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	defer unix.Close(fd)
	cert, e := haagentfs.ReadFile(fd, "grant-server.crt", 16384)
	if e != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	key, e := haagentfs.ReadFile(fd, "grant-server.key", 16384)
	defer clear(key)
	if e != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	identity, e := tls.X509KeyPair(cert, key)
	if e != nil || identity.Leaf == nil || time.Now().Before(identity.Leaf.NotBefore) || !time.Now().Before(identity.Leaf.NotAfter) {
		return nil, hapgprimary.ErrWriterIngress
	}
	pem, e := haagentfs.ReadFile(fd, "grant-client-ca.crt", 16384)
	roots := x509.NewCertPool()
	if e != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, hapgprimary.ErrWriterIngress
	}
	fingerprint, _ := hex.DecodeString(c.GrantClientSHA256)
	d := c.Switch.DCS
	w := d.Workspace
	peer := hapgprimary.RemoteFencePeer{Previous: c.Previous, Address: netip.AddrPortFrom(c.Listen, c.GrantPort), Identity: identity, Roots: roots, PeerSHA256: [32]byte(fingerprint), ExpiresAt: d.Trust.ExpiresAt}
	return &hapgprimary.WriterGrantPeer{TLS: peer, Seat: w.Seat, Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: w.Replication == "strict_sync", Key: c.GrantKey}, nil
}
