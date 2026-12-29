package haapps

import (
	"fmt"
	"strconv"
	"strings"

	"supabase-manager/internal/contracts"
)

const (
	authImage   = "supabase/gotrue:v2.199.0"
	authEntry   = "/bin/ash"
	authGateway = "http://managed-gateway:8080"
)

// GoTrue aborts startup if the first hostname in the URI cannot resolve.
// Retain each resolvable writer alias so TLS still checks its certificate SAN.
const authStartup = `set -eu
writers=
for host in $HA_AUTH_WRITERS; do
    if getent hosts "$host" >/dev/null; then
        writers="${writers:+$writers,}$host:5432"
    fi
done
test -n "$writers"
export GOTRUE_DB_DATABASE_URL="postgres://supabase_auth_admin:$HA_AUTH_PASSWORD@$writers/postgres?sslmode=verify-full&sslrootcert=/etc/pg-ca.crt&target_session_attrs=read-write&connect_timeout=3"
unset HA_AUTH_PASSWORD HA_AUTH_WRITERS
exec /usr/local/bin/auth`

func (r Runner) configureAuth(m *member, q contracts.HAAppRequest) {
	m.entry = authEntry
	m.args = []string{"-ec", authStartup}
	m.path = "http://127.0.0.1:9999/health"
	m.mounts = r.postgresMount(q)
	// Keep ownership reproducible for check and stop, neither of which carries credentials.
	identity := fmt.Sprintf("%s\x00%d\x00%d", authImage, q.Auth, q.AuthPool)
	if q.AuthAPI != "" {
		identity += "\x00" + q.AuthAPI + "\x00" + q.AuthSite
	}
	if q.AuthEgress != "" {
		identity += "\x00" + q.AuthEgress
	}
	if q.AuthManualLinking {
		identity += "\x00manual-linking-v1"
	}
	m.bindLabel(identity)
}

// Preserve the private issuer. Only explicitly bound deployments use an external callback.
func authCreate(q contracts.HAAppRequest, args []string) ([]string, []string) {
	// ValidAt requires an unpadded base64url password, safe as a URI component.
	api, site := authGateway, authGateway
	if q.AuthAPI != "" {
		api, site = q.AuthAPI, q.AuthSite
	}
	if q.AuthEgress != "" {
		args = append(args, "--add-host", q.AuthEgress, "--env", "HTTPS_PROXY=http://social-edge:3128", "--env", "NO_PROXY=")
	}
	if q.AuthManualLinking {
		args = append(args, "--env", "GOTRUE_SECURITY_MANUAL_LINKING_ENABLED=true", "--env", "GOTRUE_URI_ALLOW_LIST="+site+"/auth/callback,"+site+"/auth/link/callback")
	}
	env := []string{"HA_AUTH_PASSWORD=" + q.Password, "GOTRUE_JWT_SECRET=" + q.JWTSecret}
	for _, variable := range []string{
		"HA_AUTH_PASSWORD", "GOTRUE_JWT_SECRET", "HA_AUTH_WRITERS=" + strings.Join(q.Hosts, " "),
		"GOTRUE_API_HOST=0.0.0.0", "GOTRUE_API_PORT=9999",
		"GOTRUE_DB_DRIVER=postgres", "GOTRUE_DB_MAX_POOL_SIZE=" + strconv.Itoa(q.AuthPool),
		"GOTRUE_JWT_ADMIN_ROLES=service_role", "GOTRUE_JWT_AUD=authenticated",
		"GOTRUE_JWT_DEFAULT_GROUP_NAME=authenticated", "GOTRUE_JWT_EXP=3600",
		"GOTRUE_JWT_ISSUER=" + authGateway + "/auth/v1",
		"GOTRUE_SITE_URL=" + site, "API_EXTERNAL_URL=" + api + "/auth/v1",
		"GOTRUE_EXTERNAL_EMAIL_ENABLED=true", "GOTRUE_MAILER_AUTOCONFIRM=true",
		"GOTRUE_EXTERNAL_PHONE_ENABLED=false", "GOTRUE_EXTERNAL_ANONYMOUS_USERS_ENABLED=false",
	} {
		args = append(args, "--env", variable)
	}
	return env, args
}
