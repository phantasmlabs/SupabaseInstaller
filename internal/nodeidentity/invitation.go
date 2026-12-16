package nodeidentity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
)

// The token carries its binding so the operator only has to transfer one
// secret. Only its digest is stored. A token alone cannot prove key ownership.
func NewToken(id string, generation int64) (string, error) {
	if !ValidName(id) || id == "local" || generation < 1 {
		return "", ErrIdentity
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return id + "." + strconv.FormatInt(generation, 10) + "." + base64.RawURLEncoding.EncodeToString(random[:]), nil
}
func ParseToken(token string) (string, int64, error) {
	fields := strings.Split(token, ".")
	if len(fields) != 3 || !ValidName(fields[0]) || fields[0] == "local" || len(fields[2]) != 43 {
		return "", 0, ErrIdentity
	}
	gen, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || gen < 1 || strconv.FormatInt(gen, 10) != fields[1] {
		return "", 0, ErrIdentity
	}
	secret, err := base64.RawURLEncoding.Strict().DecodeString(fields[2])
	if err != nil || len(secret) != 32 {
		return "", 0, ErrIdentity
	}
	return fields[0], gen, nil
}
func Digest(token string) []byte { sum := sha256.Sum256([]byte(token)); return sum[:] }

// The v1 heartbeat confirms exactly this read-only capability set.
func CapabilitiesV1() []string { return []string{"host.resources", "host.ports"} }

const (
	RuntimeCapability = "projects.runtime"
	TLSCapability     = "managed.tls"
)

// Agents advertise a complete, versioned set. A read-only Agent never
// receives project requests solely because it can answer a heartbeat.
func Capabilities(version int) []string {
	switch version {
	case 1:
		return CapabilitiesV1()
	case 2:
		return append(CapabilitiesV1(), RuntimeCapability)
	case 3:
		return append(CapabilitiesV1(), RuntimeCapability, TLSCapability)
	default:
		return nil
	}
}
