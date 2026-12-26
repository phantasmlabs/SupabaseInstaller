package authadmin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

const k3sPrefix = "ha.k3s-"

// The operator projects the installer record and matching project Secret into
// Manager. Neither the destination nor the credential is supplied by the UI.
type k3sBinding struct {
	StudioPort int    `json:"studioPort,omitempty"`
	StorageIP  string `json:"storageIP,omitempty"`
	Operation  string `json:"operation"`
	Cluster    string `json:"cluster"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	API        string `json:"api"`
	Site       string `json:"site"`
	AuthIP     string `json:"authIP"`
	TokenFile  string `json:"tokenFile"`
}

type k3sConnection struct {
	binding     k3sBinding
	fingerprint [32]byte
	token       []byte
	client      *http.Client
}

func (s *Service) K3sID() string {
	if s.k3s == nil {
		return ""
	}
	return k3sPrefix + s.k3s.binding.Operation
}

func (s *Service) K3sProject() map[string]string {
	if s.k3s == nil {
		return nil
	}
	b := s.k3s.binding
	out := map[string]string{"cluster": b.Cluster, "id": s.K3sID(), "name": b.Name, "namespace": b.Namespace, "api": b.API, "site": b.Site}
	if b.StudioPort == 18092 {
		out["studioPort"] = "18092"
	}
	if b.StorageIP != "" {
		out["storage"] = "enabled"
	}
	return out
}

func (s *Service) BindK3sSocial(ctx context.Context, path string) error {
	return s.bindK3sProject(ctx, path, true, false)
}

// BindK3sProject connects the admin directory without requiring an OAuth gateway.
func (s *Service) BindK3sProject(ctx context.Context, path string) error {
	return s.bindK3sProject(ctx, path, false, false)
}

// VerifyK3sProject requires an existing binding. An offline upgrade must not
// create a binding even on a temporary copy when the mounted credentials drift.
func (s *Service) VerifyK3sProject(ctx context.Context, path string) error {
	return s.bindK3sProject(ctx, path, false, true)
}

func (s *Service) bindK3sProject(ctx context.Context, path string, social, verifyOnly bool) error {
	return s.readK3sProject(ctx, path, social, verifyOnly, false)
}

// VerifyStandardSource is only for the read-only host inspector. The standard
// Manager's LoadCredential mounts are private to its systemd namespace.
// Staging and serving still require the real projected credentials.
func (s *Service) VerifyStandardSource(ctx context.Context) error {
	return s.readK3sProject(ctx, "/etc/sbi-standard-manager/binding", false, true, true)
}

func (s *Service) readK3sProject(ctx context.Context, path string, social, verifyOnly, source bool) error {
	invalid := errors.New("invalid K3s Auth project binding")
	if s.SocialHA != nil || s.k3s != nil || !filepath.IsAbs(path) {
		return invalid
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 8192 {
		return invalid
	}
	var b k3sBinding
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&b) != nil || dec.Decode(new(any)) != io.EOF {
		return invalid
	}
	if b.StorageIP != "" {
		storage, err := netip.ParseAddr(b.StorageIP)
		if err != nil || !storage.Is4() || !storage.IsPrivate() {
			return invalid
		}
	}
	ip, err := netip.ParseAddr(b.AuthIP)
	label := regexp.MustCompile("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$")
	if err != nil || !ip.Is4() || !ip.IsPrivate() || !label.MatchString(b.Name) || !label.MatchString(b.Namespace) ||
		!regexp.MustCompile("^[a-f0-9]{32}$").MatchString(b.Operation) ||
		!regexp.MustCompile("^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$").MatchString(b.Cluster) ||
		(social && !contracts.SocialHTTPSOrigin(s.SocialOrigin)) || !contracts.SocialHTTPSOrigin(b.API) || !contracts.SocialHTTPSOrigin(b.Site) ||
		b.API == s.SocialOrigin || b.Site == s.SocialOrigin || !filepath.IsAbs(b.TokenFile) {
		return invalid
	}
	if source {
		if !verifyOnly || b.TokenFile != "/run/credentials/sbi-standard-manager.service/token" {
			return invalid
		}
		b.TokenFile = "/etc/sbi-standard-manager/token"
	}
	token, err := os.ReadFile(b.TokenFile)
	if err != nil || len(token) > 8192 || !regexp.MustCompile("^[A-Za-z0-9_-]+[.][A-Za-z0-9_-]+[.][A-Za-z0-9_-]+$").Match(token) {
		return invalid
	}
	claims, err := base64.RawURLEncoding.DecodeString(strings.Split(string(token), ".")[1])
	var payload struct {
		Role string
		Exp  int64
	}
	if err != nil || json.Unmarshal(claims, &payload) != nil || payload.Role != "service_role" || payload.Exp <= time.Now().Unix() {
		return invalid
	}
	// The service address and mount path can change. Pin the actual project
	// credentials and cluster identity rather than a replaceable Service IP.
	identity, _ := json.Marshal([]string{b.Cluster, b.Namespace, b.Name, b.API, b.Site, b.Operation})
	fingerprint := sha256.Sum256(append(identity, token...))
	if verifyOnly {
		if !s.store.K3sSocialReady(ctx, k3sPrefix+b.Operation, fingerprint[:]) {
			return invalid
		}
		return nil
	}
	if err := s.store.BindK3sSocial(ctx, k3sPrefix+b.Operation, fingerprint[:]); err != nil {
		return err
	}
	s.k3s = &k3sConnection{binding: b, fingerprint: fingerprint, token: token, client: &http.Client{
		Timeout: 12 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect denied") },
	}}
	return nil
}

func (s *Service) k3sReady(ctx context.Context, id string) bool {
	return s.k3s != nil && id == s.K3sID() && s.store.K3sSocialReady(ctx, id, s.k3s.fingerprint[:])
}

// BoundProject checks the live catalog against the boot-time credential fingerprint.
func (s *Service) BoundProject(ctx context.Context, id string) bool { return s.k3sReady(ctx, id) }
