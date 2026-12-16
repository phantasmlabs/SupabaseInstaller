package contracts

import (
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

var socialHost = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// Origins are operator settings, never inferred from request headers.
func SocialHTTPSOrigin(value string) bool {
	u, err := url.Parse(value)
	return err == nil && len(u.Host) <= 253 && socialHost.MatchString(u.Host) && value == "https://"+u.Host
}
func ValidAuthOrigins(auth int, api, site, egress string) bool {
	if egress != "" {
		host, raw, ok := strings.Cut(egress, ":")
		ip, err := netip.ParseAddr(raw)
		if !ok || api == "" || !SocialHTTPSOrigin("https://"+host) || err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return false
		}
	}
	return api == "" && site == "" || auth > 0 && SocialHTTPSOrigin(api) && SocialHTTPSOrigin(site)
}
