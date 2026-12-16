package contracts

import (
	"net/netip"
	"regexp"
	"strings"
)

// HAWriterEndpoint identifies the stable primary-only ingress, never a member.
type HAWriterEndpoint struct {
	Host string
	Port int
}

func (w HAWriterEndpoint) Valid() bool {
	return ValidHAHost(w.Host) && w.Port >= 1 && w.Port <= 65535
}

var dnsLabel = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")

func ValidHAHost(host string) bool {
	if len(host) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	parts := strings.Split(host, ".")
	if len(parts) < 2 || parts[len(parts)-1] == "localhost" || !strings.ContainsAny(parts[len(parts)-1], "abcdefghijklmnopqrstuvwxyz") {
		return false
	}
	for _, label := range parts {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}
