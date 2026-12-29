package haapps

import (
	"crypto/x509"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"supabase-manager/internal/contracts"
)

const storageImage = "supabase/storage-api:v1.98.7"

// Test access from the isolated application network before Storage runs any
// database migrations. Do not print SDK errors containing backend metadata.
const storageStartup = `set -eu
export DATABASE_SSL_ROOT_CERT="$(cat /etc/pg-ca.crt)"
test -n "$DATABASE_SSL_ROOT_CERT"
node - <<'JS'
const { S3Client, HeadBucketCommand } = require("@aws-sdk/client-s3")
const client = new S3Client({
  endpoint: process.env.GLOBAL_S3_ENDPOINT, region: process.env.REGION,
  forcePathStyle: true, maxAttempts: 1
})
client.send(new HeadBucketCommand({ Bucket: process.env.GLOBAL_S3_BUCKET }),
            { abortSignal: AbortSignal.timeout(5000) })
  .catch(() => {process.exitCode = 1})
  .finally(() => client.destroy())
JS
exec node dist/start/server.js`

func validStorageCredential(s string) bool {
	return len(s) > 0 && len(s) <= 512 && strings.IndexFunc(s, func(r rune) bool {
		return r < '!' || r > '~'
	}) == -1
}

func (r Runner) configureStorage(m *member, q contracts.HAAppRequest, i int) error {
	w := q.DCS.Workspace
	m.bindLabel(fmt.Sprintf("%s\x00%d\x00%d\x00%s", storageImage, q.Storage, q.StoragePool, q.StorageBackendSHA256))
	m.entry = "/bin/sh"
	m.args = []string{"-ec", storageStartup}
	m.path = "http://127.0.0.1:5000/status"
	m.mounts = r.postgresMount(q)
	caFile := os.Getenv("HA_STORAGE_S3_CA_FILE")
	if caFile != "" && q.Action != "stop" {
		if !filepath.IsAbs(caFile) || filepath.Clean(caFile) != caFile || strings.ContainsAny(caFile, ",\"\r\n") {
			return unavailable
		}
		info, err := os.Lstat(caFile)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return unavailable
		}
		pem, err := os.ReadFile(caFile)
		if err != nil || strings.Contains(string(pem), "PRIVATE KEY") || !x509.NewCertPool().AppendCertsFromPEM(pem) {
			return unavailable
		}
		m.mounts = append(m.mounts, mount{"bind", caFile, "/etc/storage-s3-ca.crt", true})
	}
	if q.Action != "start" && q.Action != "probe" {
		return nil
	}
	endpoint, bucket, region := os.Getenv("HA_STORAGE_S3_ENDPOINT"), os.Getenv("HA_STORAGE_S3_BUCKET"), os.Getenv("HA_STORAGE_S3_REGION")
	key, secret := os.Getenv("HA_STORAGE_S3_ACCESS_KEY_ID"), os.Getenv("HA_STORAGE_S3_SECRET_ACCESS_KEY")
	hash := contracts.HAStorageBackendSHA256(endpoint, bucket, region)
	if hash == "" || hash != q.StorageBackendSHA256 || !validStorageCredential(key) || !validStorageCredential(secret) || i < 1 || i > q.Storage || q.StoragePool < 1 || q.Rest < 1 || len(q.Hosts) < 2 {
		return unavailable
	}
	if q.Action == "probe" {
		return nil
	}
	writer := writerHost(q, i)
	uri := "postgresql://" + url.UserPassword("supabase_storage_admin", q.Password).String() + "@" + writer + ":5432/postgres?sslmode=verify-full&sslrootcert=" + caPath
	rest := "rest-" + strings.ToLower(w.Seat) + "-" + strconv.Itoa(1+(i-1)%q.Rest)
	m.env = []string{
		"AUTH_JWT_SECRET=" + q.JWTSecret, "DATABASE_URL=" + uri, "DATABASE_MAX_CONNECTIONS=" + strconv.Itoa(q.StoragePool),
		"POSTGREST_URL=http://" + rest + ":3000", "STORAGE_PUBLIC_URL=http://managed-gateway:8080",
		"STORAGE_BACKEND=s3", "GLOBAL_S3_BUCKET=" + bucket, "GLOBAL_S3_ENDPOINT=" + endpoint,
		"GLOBAL_S3_FORCE_PATH_STYLE=true", "AWS_ACCESS_KEY_ID=" + key, "AWS_SECRET_ACCESS_KEY=" + secret,
		"AWS_EC2_METADATA_DISABLED=true", "REGION=" + region, "TENANT_ID=" + w.ServerID,
		"ENABLE_IMAGE_TRANSFORMATION=false", "S3_PROTOCOL_ENABLED=false", "FILE_SIZE_LIMIT=52428800",
	}
	if caFile != "" {
		m.env = append(m.env, "NODE_EXTRA_CA_CERTS=/etc/storage-s3-ca.crt")
	}
	return nil
}
