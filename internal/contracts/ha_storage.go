package contracts

import (
	"crypto/sha256"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var storageDNSLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validStorageDNS(name string) bool {
	if len(name) > 253 || net.ParseIP(name) != nil || name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return false
	}
	for _, part := range strings.Split(name, ".") {
		if !storageDNSLabel.MatchString(part) {
			return false
		}
	}
	return true
}

// HAStorageBackendSHA256 binds every seat to the same shared object namespace.
// Credentials stay local to the Agent and are intentionally excluded.
func HAStorageBackendSHA256(endpoint, bucket, region string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || !validStorageDNS(u.Hostname()) || endpoint != "https://"+u.Host || strings.HasSuffix(u.Host, ":") ||
		len(bucket) < 3 || len(bucket) > 63 || !validStorageDNS(bucket) || !storageDNSLabel.MatchString(region) {
		return ""
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
			return ""
		}
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte("ha-storage-s3-v1\x00"+endpoint+"\x00"+bucket+"\x00"+region)))
}
