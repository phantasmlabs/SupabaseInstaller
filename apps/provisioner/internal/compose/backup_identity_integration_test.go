//go:build integration

package compose

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackupIdentityComposeWarning(t *testing.T) {
	image := os.Getenv("SBI_TEST_BACKUP_IMAGE")
	if image == "" {
		t.Skip("set SBI_TEST_BACKUP_IMAGE to a cached Supabase PostgreSQL image")
	}
	if image != "supabase/postgres:17.6.1.136" && image != "public.ecr.aws/supabase/postgres:17.6.1.156" {
		t.Fatal("unexpected image")
	}
	dir := t.TempDir()
	ref := ProjectRef{Slug: "proof-" + strings.ToLower(rand.Text()), Dir: dir}
	// Compose versions differ in when they warn about missing variables.
	// Inject a diagnostic on exec only, keeping Docker and PostgreSQL real.
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	shim := `#!/bin/sh
case " $* " in
  *" exec -T db psql "*) echo "warning: optional variable is unset" >&2 ;;
esac
exec "` + docker + `" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	spec := fmt.Sprintf(`services:
  db:
    image: %s
    network_mode: none
    environment:
      POSTGRES_PASSWORD: %s
      POSTGRES_DB: postgres
      POSTGRES_HOST: /var/run/postgresql
      PGPORT: "5432"
    command: ["postgres", "-c", "config_file=/etc/postgresql/postgresql.conf", "-c", "listen_addresses=localhost"]
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "postgres", "-h", "localhost"]
      interval: 1s
      retries: 60
    volumes:
      - db-config:/etc/postgresql-custom
volumes:
  db-config:
    labels:
      io.supabase-manager.project-id: fixture
`, image, rand.Text())
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(OSExecutor{})
	run := func(args ...string) {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if out, err := r.executor.Run(ctx, "docker", append(r.baseArgs(ref), args...), nil); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	defer run("down", "-v")
	run("up", "-d", "--wait", "--pull", "never")
	secret := rand.Text() + rand.Text()
	id, err := r.EnsureBackupIdentity(t.Context(), ref, "fixture", secret, "")
	if err != nil {
		t.Fatal(err)
	}
	if next, err := r.EnsureBackupIdentity(t.Context(), ref, "fixture", secret, id); err != nil || next != id {
		t.Fatalf("recheck: %v", err)
	}
	if _, err := r.EnsureBackupIdentity(t.Context(), ref, "fixture", secret+"changed", id); err == nil {
		t.Fatal("accepted conflicting key")
	}
}
