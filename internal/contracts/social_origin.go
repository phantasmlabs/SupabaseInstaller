package contracts

import (
	"net/url"
	"regexp"
)

var socialHost = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// Origins are operator settings, never inferred from request headers.
func SocialHTTPSOrigin(value string) bool {
	u, err := url.Parse(value)
	return err == nil && len(u.Host) <= 253 && socialHost.MatchString(u.Host) && value == "https://"+u.Host
}
