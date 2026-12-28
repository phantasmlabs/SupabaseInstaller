package site

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const adminStart = "# BEGIN SupaManager local Auth\n"
const adminEnd = "# END SupaManager local Auth\n"

var managedAPI = regexp.MustCompile(`(?m)^    location /auth \{ proxy_pass http://127\.0\.0\.1:([0-9]{1,5}); \}$`)

// Only the Agent's validated slug and upstream port select the socket.
// The host directory is traversable by the Manager group, never writable by it.
func adminSite(slug string, port int) string {
	return fmt.Sprintf(adminStart+`server {
    listen unix:/var/lib/sbi-auth/%s-%d.sock;
    server_name localhost;
    access_log off;
    error_log /dev/null;
    client_max_body_size 1m;
    location ~ ^/auth/v1/admin/(users|invite|oauth/clients|custom-providers(/custom:[a-z]+)?)$ {
        proxy_http_version 1.1;
        proxy_connect_timeout 3s;
        proxy_read_timeout 18s;
        proxy_set_header Cookie "";
        proxy_pass http://127.0.0.1:%d;
    }
    location / { return 403; }
}
`+adminEnd, slug, port, port)
}
func updateAdmin(name, contents string, enabled bool) (string, error) {
	if after, ok := strings.CutPrefix(contents, adminStart); ok {
		_, rest, found := strings.Cut(after, adminEnd)
		if !found {
			return "", fmt.Errorf("invalid managed Auth block in %s", name)
		}
		contents = rest
	}
	if !enabled {
		return contents, nil
	}
	match := managedAPI.FindStringSubmatch(contents)
	if match == nil {
		return "", fmt.Errorf("missing managed API in %s", name)
	}
	port, err := strconv.Atoi(match[1])
	slug := strings.TrimSuffix(strings.TrimPrefix(name, "supabase-manager-"), ".conf")
	if err != nil || !validPort(port) || !slugPattern.MatchString(slug) {
		return "", fmt.Errorf("invalid managed API in %s", name)
	}
	return adminSite(slug, port) + contents, nil
}
