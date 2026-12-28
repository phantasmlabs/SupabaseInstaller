package authadmin

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

var managedSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// The project API listens only on the host loopback. Pin each local request
// to its managed site's socket and never forward credentials across redirects.
func localAdminClient(dir, slug string, port int) (*http.Client, error) {
	if !managedSlug.MatchString(slug) || port < 1 || port > 65535 || !filepath.IsAbs(dir) {
		return nil, &Error{503, "AUTH_UNAVAILABLE", "Invalid managed Auth route"}
	}
	socket := filepath.Join(dir, slug+"-"+strconv.Itoa(port)+".sock")
	return &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", socket)
		}}}, nil
}
