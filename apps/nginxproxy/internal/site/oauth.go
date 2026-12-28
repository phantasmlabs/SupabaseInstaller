package site

import (
	"context"
	"fmt"
	"os"
	"strings"
)

const apiAnchor = "    location /auth { proxy_pass http://127.0.0.1:"
const oauthStart = "    # BEGIN SupaManager OAuth\n"
const oauthEnd = "    # END SupaManager OAuth\n"

// Zone names use validated managed site names, independent of domain changes.
func oauthZone(name string) string {
	return "limit_req_zone $binary_remote_addr zone=oauth_" + name + ":256k rate=50r/s;\n"
}

// The upstream and Host are host-controlled. Never pass Studio cookies,
// expose the bridge, or log authorization codes and tokens.
func withOAuth(name string, port int, contents string) string {
	if port == 0 {
		return contents
	}
	block := oauthStart + fmt.Sprintf(`    location ~ ^/oauth/v1/(wechat|weibo|alipay|taobao|douyin|tiktok)/(authorize|callback|token|userinfo)$ {
        if ($host != $server_name) { return 404; }
        limit_req zone=oauth_%s burst=100 nodelay;
        access_log off;
        error_log /dev/null;
        client_max_body_size 16k;
        proxy_pass http://127.0.0.1:%d;
        proxy_connect_timeout 2s;
        proxy_set_header Host $server_name;
        proxy_set_header Authorization $http_authorization;
        proxy_set_header Cookie "";
    }
    location /oauth/v1/ { return 404; }
`, name, port) + oauthEnd
	return oauthZone(name) + strings.Replace(contents, apiAnchor, block+apiAnchor, 1)
}

// Refresh only active Agent links. Keep certificates, Studio credentials
// and the rest of each site intact. Apply validates and rolls back per site.
func (s Store) RefreshOAuth(ctx context.Context, port int, localAdmin bool) error {
	entries, err := os.ReadDir(s.enabledDirectory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !availableNamePattern.MatchString(name) || entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		link, err := os.Readlink(s.enabledPath(name))
		if err != nil {
			return err
		}
		if link != s.availablePath(name) {
			continue
		}
		file, err := snapshotFile(link)
		if err != nil {
			return err
		}
		original := string(file.data)
		if strings.Count(original, apiAnchor) != 1 || !strings.Contains(original, "    location /rest { proxy_pass http://127.0.0.1:") {
			continue
		}
		contents, err := updateAdmin(name, original, false)
		if err != nil {
			return err
		}
		if before, after, ok := strings.Cut(contents, oauthStart); ok {
			_, rest, found := strings.Cut(after, oauthEnd)
			if !found || !strings.HasPrefix(rest, apiAnchor) {
				return fmt.Errorf("invalid managed OAuth block in %s", name)
			}
			contents = strings.TrimPrefix(before, oauthZone(name)) + rest
		}
		contents = withOAuth(name, port, contents)
		if localAdmin {
			contents, err = updateAdmin(name, contents, true)
			if err != nil {
				return err
			}
		}
		if contents != original {
			if err := s.Apply(ctx, RenderedSite{AvailableName: name, Contents: contents}); err != nil {
				return fmt.Errorf("refresh OAuth for %s: %w", name, err)
			}
		}
	}
	return nil
}
