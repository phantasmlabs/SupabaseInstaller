package hapki

import (
	"bytes"
	"crypto/x509"
	"errors"
	"strings"
	"time"
)

var errRotation = errors.New("invalid HA trust rotation")

// RotationRoots builds the public CA files for one Agent's overlap window.
// The caller must authenticate both immutable file sets against their pinned
// receipts before calling. Keep the current leaf identities until every seat
// trusts the overlap, then roll the leaves and finally retire the old CAs.
// These files are separate from both original sets and contain no leaf keys.
func RotationRoots(scope, seat string, current, next map[string][]byte, currentExpiry, nextExpiry, now time.Time) (map[string][]byte, error) {
	if !currentExpiry.Before(nextExpiry) || len(current) != len(next) || (len(current) != 11 && len(current) != 14) {
		return nil, errRotation
	}
	// No public key may move between roles or survive into the next generation.
	seen := make(map[string]bool)
	validate := func(files map[string][]byte, expiry time.Time) bool {
		dcs, pg := map[string][]byte{}, map[string][]byte{}
		for name, data := range files {
			if len(data) == 0 || len(data) > 4096 {
				return false
			}
			if strings.HasPrefix(name, "pg-") {
				pg[name] = data
			} else {
				dcs[name] = data
			}
			if strings.HasSuffix(name, ".crt") {
				c, err := x509.ParseCertificate(singlePEM(data, "CERTIFICATE"))
				if err != nil || seen[string(c.RawSubjectPublicKeyInfo)] {
					return false
				}
				seen[string(c.RawSubjectPublicKeyInfo)] = true
			}
		}
		return VerifyMember(dcs, scope, seat, expiry, now) &&
			(len(pg) == 0 || VerifyPostgres(scope, seat, pg, expiry, now) == nil)
	}
	if !validate(current, currentExpiry) || !validate(next, nextExpiry) {
		return nil, errRotation
	}
	roots := map[string][]byte{}
	for name, data := range current {
		if strings.HasSuffix(name, "-ca.crt") {
			roots[name] = append(bytes.Clone(data), next[name]...)
		}
	}
	return roots, nil
}
