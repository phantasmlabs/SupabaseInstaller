package nodeagent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

func join(ctx context.Context, dir, origin, caFile string, input io.Reader) error {
	staged, err := load(dir, pending)
	if err != nil {
		return errors.New("prepare a node identity first")
	}
	raw, err := io.ReadAll(io.LimitReader(input, 257))
	if err != nil || len(raw) > 256 {
		return nodeidentity.ErrIdentity
	}
	token := strings.TrimSpace(string(raw))
	id, gen, err := nodeidentity.ParseToken(token)
	if err != nil || id != staged.ID {
		return nodeidentity.ErrIdentity
	}
	previous, err := load(dir, active)
	if err == nil && (previous.ID != id || previous.Address != staged.Address || previous.Grant.Generation >= gen) {
		return nodeidentity.ErrIdentity
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	request, err := staged.Pair.Enroll(id, gen, token)
	if err != nil || request.Verify(staged.Address, nodeidentity.Fingerprint(staged.Pair.Certificate), time.Now()) != nil {
		return nodeidentity.ErrIdentity
	}
	grant, err := exchange(ctx, origin, caFile, request)
	if err != nil {
		return err
	}
	if grant.NodeID != id || grant.Generation != gen {
		return nodeidentity.ErrIdentity
	}
	if _, err = nodeidentity.PeerTLS(id, staged.Address, gen, staged.Pair, grant.ManagerCertificate, true, time.Now()); err != nil {
		return err
	}
	staged.Grant = grant
	if err = save(dir, active, staged); err != nil {
		return err
	}
	return os.Remove(filepath.Join(dir, pending))
}

// The initial Manager certificate is authenticated via HTTPS. Never send
// enrollment data to a proxy from the environment or follow a redirect.
func exchange(ctx context.Context, origin, caFile string, request nodeidentity.Enrollment) (nodeidentity.Grant, error) {
	var grant nodeidentity.Grant
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return grant, errors.New("NODE_MANAGER_URL must be an HTTPS origin")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		cfg.RootCAs = x509.NewCertPool()
		if err != nil || !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return grant, errors.New("invalid Manager CA file")
		}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return grant, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	u.Path = nodeidentity.EnrollmentPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return grant, errors.New("invalid Manager URL")
	}
	req.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, TLSHandshakeTimeout: 5 * time.Second, TLSClientConfig: cfg, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 8192}
	defer transport.CloseIdleConnections()
	res, err := transport.RoundTrip(req)
	if err != nil {
		return grant, errors.New("cannot reach or verify HTTPS Manager")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || nodeapi.Decode(res.Body, &grant) != nil {
		return nodeidentity.Grant{}, errors.New("Manager did not accept the enrollment")
	}
	return grant, nil
}
