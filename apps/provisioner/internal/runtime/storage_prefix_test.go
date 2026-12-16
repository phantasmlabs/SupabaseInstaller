package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/render"
	"supabase-manager/internal/contracts"
)

type storageWriteDuringPull struct{ *rotationTestRunner }

func (r storageWriteDuringPull) Pull(_ context.Context, ref compose.ProjectRef) error {
	return os.MkdirAll(filepath.Join(ref.Dir, "volumes/storage/project-1"), 0700)
}

func TestStoragePrefixRecheckedBeforePublishing(t *testing.T) {
	b, runner, old := storageRuntime(t, `GLOBAL_S3_BUCKET=""`)
	b.runner = storageWriteDuringPull{runner}
	request := reconcileRequest(baseConfig(), 1, 2)
	request.PullImages = true
	if _, err := b.Reconcile(t.Context(), request); !errors.Is(err, errStoragePrefix) {
		t.Fatalf("accepted a late file root change: %v", err)
	}
	current, err := b.projectFS.CurrentRuntimeGeneration("bee")
	if err != nil || old.EnvFile != current.EnvFile || len(runner.recreated) != 0 {
		t.Fatal("published a new prefix after Storage gained content")
	}
}

func storageRuntime(t *testing.T, previous string) (*Backend, *rotationTestRunner, projectfs.RuntimeRef) {
	t.Helper()
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	runner := &rotationTestRunner{}
	b := NewBackend(root, runner, &sequenceInspector{})
	if _, err := b.Reconcile(t.Context(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	ref, err := root.CurrentRuntimeGeneration("bee")
	if err != nil {
		t.Fatal(err)
	}
	contents := string(mustReadRuntime(t, ref.EnvFile))
	const fresh = "GLOBAL_S3_BUCKET=stub\n"
	if strings.Count(contents, fresh) != 1 || !strings.Contains(contents, "STORAGE_TENANT_ID=project-1\n") {
		t.Fatal("new local file storage lacks a usable root or project tenant")
	}
	if err := os.WriteFile(ref.EnvFile, []byte(strings.Replace(contents, fresh, previous+"\n", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	return b, runner, ref
}

func TestReconcileStoragePrefix(t *testing.T) {
	for _, tc := range []struct {
		name, previous, want string
		populated, recreate  bool
	}{
		{"empty", `GLOBAL_S3_BUCKET=""`, "stub", false, true},
		{"legacy", `GLOBAL_S3_BUCKET=""`, `""`, true, false},
		{"unquoted", "GLOBAL_S3_BUCKET=", `""`, true, false},
		{"quoted", "GLOBAL_S3_BUCKET=''", `""`, true, false},
		{"configured", `GLOBAL_S3_BUCKET="archive.v1"`, "archive.v1", true, false},
		{"current", "GLOBAL_S3_BUCKET=stub", "stub", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, runner, old := storageRuntime(t, tc.previous)
			dir := filepath.Join(old.ProjectDir, "volumes/storage")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "existing-object")
			if tc.populated {
				if err := os.WriteFile(file, []byte("bytes"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := b.Reconcile(t.Context(), reconcileRequest(baseConfig(), 1, 2))
			if err != nil {
				t.Fatal(err)
			}
			current, err := b.projectFS.CurrentRuntimeGeneration("bee")
			if err != nil || !strings.Contains(string(mustReadRuntime(t, current.EnvFile)), "GLOBAL_S3_BUCKET="+tc.want+"\n") {
				t.Fatal("incorrect file prefix in selected generation")
			}
			if slices.Contains(runner.recreated, "storage") != tc.recreate || slices.Contains(result.RecreatedServices, "storage") != tc.recreate {
				t.Fatal("Storage recreation did not match the actual prefix change")
			}
			metadata, err := b.projectFS.Metadata("bee")
			if err != nil || metadata.Configuration.Storage.Bucket != "" {
				t.Fatal("runtime prefix leaked into canonical configuration")
			}
			if tc.populated && string(mustReadRuntime(t, file)) != "bytes" {
				t.Fatal("existing file changed")
			}
		})
	}
}

func TestRotateDatabasePasswordPreservesStoragePrefix(t *testing.T) {
	b, _, old := storageRuntime(t, `GLOBAL_S3_BUCKET=""`)
	if err := os.MkdirAll(filepath.Join(old.ProjectDir, "volumes/storage/project-1"), 0700); err != nil {
		t.Fatal(err)
	}
	req := reconcileRequest(baseConfig(), 1, 2)
	req.Secrets.DatabasePassword = "new-db-password"
	_, err := b.RotateDatabasePassword(t.Context(), contracts.RotateDatabasePasswordRequest{
		OperationKind: "ROTATE_DATABASE_PASSWORD", OperationID: "rotate", IdempotencyKey: "rotate-prefix",
		ProjectID: req.ProjectID, ProjectName: req.ProjectName, Slug: req.Slug, ExpectedRevision: 1, NextRevision: 2,
		OldPassword: "db-password", NewPassword: req.Secrets.DatabasePassword, Configuration: req.Configuration, Secrets: req.Secrets,
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := b.projectFS.CurrentRuntimeGeneration("bee")
	if err != nil || current.EnvFile == old.EnvFile || !strings.Contains(string(mustReadRuntime(t, current.EnvFile)), "GLOBAL_S3_BUCKET=\"\"\n") {
		t.Fatal("rotation did not retain the occupied legacy file root")
	}
}

func TestReconcileStoragePrefixRejectsAmbiguousRoots(t *testing.T) {
	for _, tc := range []struct{ name, previous string }{
		{"missing", ""},
		{"duplicate", "GLOBAL_S3_BUCKET=stub\nGLOBAL_S3_BUCKET="},
		{"unsafe", "GLOBAL_S3_BUCKET=../private"},
		{"linked directory", `GLOBAL_S3_BUCKET=""`},
		{"linked env", "GLOBAL_S3_BUCKET=stub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, runner, old := storageRuntime(t, tc.previous)
			dir := filepath.Join(old.ProjectDir, "volumes/storage")
			if tc.name == "linked directory" {
				if err := os.Symlink(t.TempDir(), dir); err != nil {
					t.Fatal(err)
				}
			} else if err := os.MkdirAll(filepath.Join(dir, "existing"), 0700); err != nil {
				t.Fatal(err)
			}
			if tc.name == "linked env" {
				if err := os.Rename(old.EnvFile, old.EnvFile+".save"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(".env.save", old.EnvFile); err != nil {
					t.Fatal(err)
				}
			}
			_, err := b.Reconcile(t.Context(), reconcileRequest(baseConfig(), 1, 2))
			if !errors.Is(err, errStoragePrefix) || runner.validated != 1 {
				t.Fatalf("unsafe prefix reached candidate validation: %v", err)
			}
			current, err := b.projectFS.CurrentRuntimeGeneration("bee")
			if err != nil || current.EnvFile != old.EnvFile {
				t.Fatal("changed runtime on ambiguous storage")
			}
		})
	}
}

func TestStoragePrefixLegacyEnvAndExternalStorage(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dir := projectPathForTest(t, root)
	if err := os.MkdirAll(filepath.Join(dir, "volumes/storage/existing"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("GLOBAL_S3_BUCKET=\n"), 0600); err != nil {
		t.Fatal(err)
	}
	b := NewBackend(root, &fakeReconcileRunner{}, &sequenceInspector{})
	input := render.Input{Slug: "bee", Configuration: baseConfig()}
	if changed, err := b.prepareStoragePrefix(&input); err != nil || changed || input.PreviousFilePrefix == nil || *input.PreviousFilePrefix != "" {
		t.Fatalf("legacy root was lost: %v", err)
	}
	for _, backend := range []contracts.StorageBackend{contracts.StorageBackendS3, contracts.StorageBackendAWSS3, contracts.StorageBackendR2} {
		input.PreviousFilePrefix = nil
		input.Configuration.Storage = contracts.StorageConfig{Backend: backend, Bucket: "external-bucket"}
		if changed, err := b.prepareStoragePrefix(&input); err != nil || changed || input.PreviousFilePrefix != nil {
			t.Fatalf("local root affected %s: %v", backend, err)
		}
	}
}
