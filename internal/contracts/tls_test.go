package contracts

import (
	"strings"
	"testing"
)

func TestManagedTLSPathsUseBaseDomainLabel(t *testing.T) {
	got, err := ManagedTLSPaths("cloudflare-origin", "https://beegame.studio")
	if err != nil {
		t.Fatal(err)
	}
	if got.CertificateName != "cloudflare-origin" {
		t.Fatalf("certificate name = %q", got.CertificateName)
	}
	if got.CertificateFile != "/etc/nginx/ssl/cloudflare-origin-beegame.pem" {
		t.Fatalf("certificate file = %q", got.CertificateFile)
	}
	if got.PrivateKeyFile != "/etc/nginx/ssl/cloudflare-origin-beegame.key" {
		t.Fatalf("private key file = %q", got.PrivateKeyFile)
	}
}

func TestManagedTLSPathsDoNotDuplicateAnExplicitDomainLabel(t *testing.T) {
	got, err := ManagedTLSPaths("cloudflare-origin-phantominfra", "https://phantominfra.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got.CertificateFile != "/etc/nginx/ssl/cloudflare-origin-phantominfra.pem" {
		t.Fatalf("certificate file = %q", got.CertificateFile)
	}
	if got.PrivateKeyFile != "/etc/nginx/ssl/cloudflare-origin-phantominfra.key" {
		t.Fatalf("private key file = %q", got.PrivateKeyFile)
	}
}

func TestManagedTLSPathsRejectUnsafeName(t *testing.T) {
	if _, err := ManagedTLSPaths("../origin", "https://beegame.studio"); err == nil {
		t.Fatal("ManagedTLSPaths accepted path traversal")
	}
}

func TestManagedTLSPathsRejectNonBaseDomainURL(t *testing.T) {
	if _, err := ManagedTLSPaths("cloudflare-origin", "https://localhost"); err == nil {
		t.Fatal("ManagedTLSPaths accepted a hostname without a base domain")
	}
}

func TestManagedTLSPathsNormalizeAndApplyTheDomainSuffixOnce(t *testing.T) {
	for _, name := range []string{"origin", "edge-origin", "custom42"} {
		for _, label := range []string{"bee", "my-project", "server42"} {
			for _, scheme := range []string{"http", "https"} {
				site := scheme + "://" + label + ".example.test"
				want := ManagedTLSConfig{
					CertificateName: name,
					CertificateFile: "/etc/nginx/ssl/" + name + "-" + label + ".pem",
					PrivateKeyFile:  "/etc/nginx/ssl/" + name + "-" + label + ".key",
				}
				got, err := ManagedTLSPaths(" "+strings.ToUpper(name)+" ", site)
				if err != nil || got != want {
					t.Fatalf("from %q under %q = %#v, %v, want %#v", name, site, got, err, want)
				}
				want.CertificateName += "-" + label
				got, err = ManagedTLSPaths(want.CertificateName, site)
				if err != nil || got != want {
					t.Fatalf("from explicit %q under %q = %#v, %v, want %#v", want.CertificateName, site, got, err, want)
				}
			}
		}
	}
}
