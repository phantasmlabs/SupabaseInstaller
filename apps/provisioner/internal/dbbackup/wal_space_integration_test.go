//go:build integration

package dbbackup

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWALDiskFullDocker(t *testing.T) {
	const image = "supabase/postgres:17.6.1.136"
	if os.Getenv("SBI_TEST_BACKUP_IMAGE") != image {
		t.Skip("requires cached backup fixture image")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	host, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Architecture}}", image).Output()
	arch := strings.TrimSpace(string(host))
	if err != nil || (arch != "amd64" && arch != "arm64") {
		t.Fatal("missing or unsupported fixture image")
	}
	bin := filepath.Join(t.TempDir(), "wal-space.test")
	build := exec.CommandContext(ctx, "go", "test", "-c", "-tags=integration", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build disk test: %.600s", out)
	}
	if err = os.Chmod(bin, 0555); err != nil {
		t.Fatal(err)
	}
	check := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "none", "--pull=never", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--user", "postgres", "--tmpfs", "/tmp:rw,nosuid,nodev,noexec,size=3145728,mode=1777", "--mount", "type=bind,src="+bin+",dst=/test-wal,readonly", "--env", "TMPDIR=/tmp", "--env", "SBI_WAL_TMPFS_TEST=1", "--entrypoint", "/test-wal", image, "-test.run", "^TestWALBoundedFilesystem$", "-test.v")
	out, err := check.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PASS: TestWALBoundedFilesystem/head") || !strings.Contains(string(out), "PASS: TestWALBoundedFilesystem/segment") {
		t.Fatalf("bounded storage test: %v %.800s", err, out)
	}
	t.Log("3 MiB tmpfs full during segment and head publication: no acknowledgement before successful retry")
}
