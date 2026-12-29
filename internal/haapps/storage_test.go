package haapps

import (
	"slices"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func storageRequest(t *testing.T) contracts.HAAppRequest {
	t.Helper()
	q := request(t)
	t.Setenv("HA_STORAGE_S3_CA_FILE", "")
	q.Storage, q.StoragePool = 2, 6
	q.StorageBackendSHA256 = contracts.HAStorageBackendSHA256("https://s3.private:9000", "ha-objects", "us-east-1")
	for k, v := range map[string]string{"ENDPOINT": "https://s3.private:9000", "BUCKET": "ha-objects", "REGION": "us-east-1", "ACCESS_KEY_ID": "private-access-id", "SECRET_ACCESS_KEY": "private-secret-access-key"} {
		t.Setenv("HA_STORAGE_S3_"+k, v)
	}
	return q
}

func TestStorageSharedBackendAndCredentials(t *testing.T) {
	q := storageRequest(t)
	r := Runner{Root: t.TempDir()}
	for i, writer := range q.Hosts {
		var m member
		if err := r.configureStorage(&m, q, i+1); err != nil {
			t.Fatal(err)
		}
		env, argv := m.create(q)
		for _, item := range []string{
			"DATABASE_URL=postgresql://supabase_storage_admin:" + q.Password + "@" + writer + ":5432/postgres?sslmode=verify-full&sslrootcert=/etc/pg-ca.crt",
			"AUTH_JWT_SECRET=" + q.JWTSecret, "DATABASE_MAX_CONNECTIONS=6", "POSTGREST_URL=http://rest-a-1:3000",
			"GLOBAL_S3_ENDPOINT=https://s3.private:9000", "GLOBAL_S3_BUCKET=ha-objects", "AWS_ACCESS_KEY_ID=private-access-id", "AWS_SECRET_ACCESS_KEY=private-secret-access-key",
			"TENANT_ID=" + q.DCS.Workspace.ServerID, "STORAGE_BACKEND=s3", "REGION=us-east-1",
		} {
			k, _, _ := strings.Cut(item, "=")
			if !slices.Contains(env, item) || !slices.Contains(argv, k) {
				t.Errorf("missing %s", k)
			}
		}
		for _, secret := range []string{q.Password, q.JWTSecret, "private-access-id", "private-secret-access-key", "/var/lib/storage"} {
			if strings.Contains(strings.Join(argv, " "), secret) {
				t.Fatal("unsafe storage invocation")
			}
		}
		if len(m.mounts) != 1 || m.mounts[0].Target != caPath || !m.mounts[0].ReadOnly || m.path != "http://127.0.0.1:5000/status" || !strings.Contains(m.args[1], "HeadBucketCommand") {
			t.Fatal("missing storage isolation or readiness checks")
		}
	}
}

func TestStorageRefusesBackendDriftBeforeStartup(t *testing.T) {
	for _, key := range []string{"ENDPOINT", "BUCKET", "REGION", "ACCESS_KEY_ID", "SECRET_ACCESS_KEY"} {
		t.Run(key, func(t *testing.T) {
			q := storageRequest(t)
			v := ""
			if key == "BUCKET" || key == "REGION" {
				v = "another-backend"
			}
			t.Setenv("HA_STORAGE_S3_"+key, v)
			r := Runner{Root: t.TempDir()}
			for _, action := range []string{"probe", "start", "check", "stop"} {
				q.Action = action
				var m member
				err := r.configureStorage(&m, q, 1)
				if (err != nil) != (action == "probe" || action == "start") || len(m.env) != 0 {
					t.Errorf("unexpected behavior on %s", action)
				}
			}
		})
	}
}

func TestStorageOwnershipWithoutSecrets(t *testing.T) {
	q := storageRequest(t)
	r := Runner{Root: t.TempDir()}
	initial := r.member(q, "storage", 1)
	if initial.configErr != nil {
		t.Fatal("initial configuration failed")
	}
	t.Setenv("HA_STORAGE_S3_SECRET_ACCESS_KEY", "")
	t.Setenv("HA_STORAGE_S3_CA_FILE", "relative-ca.crt")
	if m := r.member(q, "storage", 1); m.configErr == nil {
		t.Fatal("accepted invalid CA mount")
	}
	q.Action, q.Password, q.JWTSecret = "stop", "", ""
	if m := r.member(q, "storage", 1); m.configErr != nil || m.label != initial.label || len(m.env) != 0 {
		t.Fatal("missing cleanup identity")
	}
	q.StorageBackendSHA256 = contracts.HAStorageBackendSHA256("https://s3.private:9000", "different-bucket", "us-east-1")
	if m := r.member(q, "storage", 1); m.label == initial.label {
		t.Fatal("ownership not bound to bucket")
	}
}
