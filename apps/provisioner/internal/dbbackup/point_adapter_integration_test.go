//go:build integration

package dbbackup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	fixtureStorageImage   = "supabase/storage-api:v1.98.7"
	fixtureStorageKey     = "example/media/folder/bee.txt"
	fixtureStorageVersion = "11111111-2222-4333-8444-555555555555"
	fixtureStorageBody    = "recovered-local-object"
)

// Exercise the image's actual version layout, atomic replacement and xattr
// implementation. No HTTP service, database connection or SDK mock is used.
const fixtureStorageScript = `
const assert = require('node:assert/strict')
const fs = require('node:fs')
const path = require('node:path')
const xattr = require('fs-xattr')
const { Readable } = require('node:stream')
const { text } = require('node:stream/consumers')
const { FileBackend } = require('/app/dist/storage/backend/file.js')
const [mode, key, version, contents, transport] = process.argv.slice(1)
const storage = new FileBackend()
const bucket = 'stub'
const relative = path.join(bucket, key, version)
const objectFile = path.join(storage.filePath, relative)

async function put(name, id, value, type, cache) {
  const body = Readable.from([Buffer.from(value)])
  await storage.uploadObject(bucket, name, id, body, type, cache, undefined, Buffer.byteLength(value))
}
async function check(name, id, expected, type, cache) {
  const object = await storage.getObject(bucket, name, id, {})
  assert.equal(await text(object.body), expected)
  assert.equal(object.httpStatusCode, 200)
  assert.equal(object.metadata.contentLength, Buffer.byteLength(expected))
  assert.equal(object.metadata.mimetype, type)
  assert.equal(object.metadata.cacheControl, cache)
}
async function remove(name, id) {
  await storage.deleteObject(bucket, name, id)
  await assert.rejects(storage.getObject(bucket, name, id, {}), {code: 'ENOENT'})
}
async function run() {
  if (mode === 'upload') {
    const previous = 'aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee'
    await put(key, previous, 'old-version', 'application/octet-stream', 'no-store')
    await check(key, previous, 'old-version', 'application/octet-stream', 'no-store')
    await put(key, version, 'old-contents', 'application/octet-stream', 'no-store')
    await put(key, version, contents, 'text/plain', 'max-age=123')
    await remove(key, previous)
    const temporary = 'example/media/folder/temporary.txt'
    await put(temporary, version, 'temporary', 'text/plain', 'no-store')
    await remove(temporary, version)
  } else if (transport === 'tmpfs') {
    // Replay only bytes and xattrs actually supplied by the host. Uploading
    // via the adapter here would silently recreate missing metadata.
    const saved = JSON.parse(fs.readFileSync(0, 'utf8'))
    fs.mkdirSync(path.dirname(objectFile), {recursive: true})
    fs.writeFileSync(objectFile, Buffer.from(saved.body, 'base64'), {flag: 'wx'})
    for (const [name, value] of Object.entries(saved.attrs)) {
      assert.ok(name.startsWith('user.supabase.'))
      xattr.setAttributeSync(objectFile, name, Buffer.from(value, 'base64'))
    }
    fs.chmodSync(objectFile, 0o400)
  }
  await check(key, version, contents, 'text/plain', 'max-age=123')
  if (mode === 'upload') {
    const names = fs.readdirSync(storage.filePath, {recursive: true})
      .filter(name => !fs.lstatSync(path.join(storage.filePath, name)).isDirectory())
    assert.deepEqual(names, [relative])
    if (transport === 'tmpfs') {
      const attrs = {}
      for (const name of xattr.listAttributesSync(objectFile)) {
        if (name.startsWith('user.supabase.')) attrs[name] = xattr.getAttributeSync(objectFile, name).toString('base64')
      }
      process.stdout.write(JSON.stringify({body: fs.readFileSync(objectFile).toString('base64'), attrs}))
    }
  }
}
run().catch(error => { console.error(error); process.exitCode = 1 })
`

func fixtureStorageUpload(t *testing.T, ctx context.Context, storageDir string) {
	t.Helper()
	fixtureStorageAdapter(t, ctx, storageDir, "upload")
}

func fixtureStorageRead(t *testing.T, ctx context.Context, storageDir string) {
	t.Helper()
	fixtureStorageAdapter(t, ctx, storageDir, "read")
}

func fixtureStorageAdapter(t *testing.T, ctx context.Context, storageDir, mode string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(storageDir)
	if err != nil || !filepath.IsAbs(storageDir) || dir == "/" || strings.ContainsAny(dir, ",\n\r") {
		t.Fatalf("invalid temporary Storage directory: %v", err)
	}
	if mode == "upload" {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("Storage fixture requires an empty temporary directory: %v", err)
		}
	}
	transport := "bind"
	args := []string{"run", "--rm", "--pull=never", "--network", "none",
		"--cap-drop", "ALL", "--read-only", "--security-opt", "no-new-privileges:true",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--env", "STORAGE_BACKEND=file", "--env", "GLOBAL_S3_BUCKET=stub", "--env", "FILE_STORAGE_BACKEND_PATH=/var/lib/storage",
		"--env", "PGRST_JWT_SECRET=storage-fixture-only", "--env", "DATABASE_URL=postgres://stub.invalid/stub"}
	object := filepath.Join(dir, "stub", fixtureStorageKey, fixtureStorageVersion)
	var stdin []byte
	if runtime.GOOS == "darwin" {
		// Docker Desktop bind mounts returned ENOTSUP on user.supabase.*
		// xattrs. Keep the adapter unmodified and transport its actual file.
		transport = "tmpfs"
		t.Logf("Storage %s on macOS via Linux tmpfs and JSON xattr bridge (Docker Desktop bind mounts returned ENOTSUP)", mode)
		args = append(args, "--tmpfs", fmt.Sprintf("/var/lib/storage:rw,nosuid,nodev,noexec,size=1048576,uid=%d,gid=%d,mode=0700", os.Getuid(), os.Getgid()))
		if mode == "read" {
			args = append(args, "-i")
			stdin = fixtureStorageExport(t, object)
		}
	} else {
		mount := "type=bind,src=" + dir + ",dst=/var/lib/storage"
		if mode == "read" {
			mount += ",readonly"
		}
		args = append(args, "--mount", mount)
	}
	args = append(args, "--entrypoint", "node", fixtureStorageImage, "-e", fixtureStorageScript, mode,
		fixtureStorageKey, fixtureStorageVersion, fixtureStorageBody, transport)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("Storage FileBackend %s via %s: %v %.1200s", mode, transport, err, stderr.String())
	}
	if mode == "upload" && transport == "tmpfs" {
		fixtureStorageImport(t, object, out)
	}
}

type fixtureStorageSnapshot struct {
	Body  []byte            `json:"body"`
	Attrs map[string][]byte `json:"attrs"`
}

func fixtureStorageImport(t *testing.T, name string, payload []byte) {
	t.Helper()
	var saved fixtureStorageSnapshot
	if err := json.Unmarshal(payload, &saved); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(saved.Body); err != nil {
		t.Fatal(err)
	}
	for key, value := range saved.Attrs {
		if !strings.HasPrefix(key, "user.supabase.") {
			t.Fatalf("unexpected Storage xattr %q", key)
		}
		if err := unix.Fsetxattr(int(file.Fd()), key, value, 0); err != nil {
			t.Fatalf("host cannot store %s: %v", key, err)
		}
	}
}

func fixtureStorageExport(t *testing.T, name string) []byte {
	t.Helper()
	file, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, int64(len(fixtureStorageBody)+1)))
	if err != nil || string(body) != fixtureStorageBody {
		t.Fatalf("unexpected Storage fixture bytes: %v", err)
	}
	attrs, err := readObjectAttrs(file)
	if err != nil {
		t.Fatal(err)
	}
	saved := fixtureStorageSnapshot{Body: body, Attrs: map[string][]byte{}}
	for k, v := range attrs {
		saved.Attrs["user.supabase."+k] = []byte(v)
	}
	payload, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestPointStorageAdapterDocker(t *testing.T) {
	if os.Getenv("SBI_TEST_BACKUP_IMAGE") != "supabase/postgres:17.6.1.136" {
		t.Skip("requires explicit opt-in to the cached backup image fixtures")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	fixtureStorageUpload(t, ctx, dir)
	object := filepath.Join(dir, "stub", fixtureStorageKey, fixtureStorageVersion)
	if err := filepath.WalkDir(dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (name != object || !d.Type().IsRegular()) {
			return fmt.Errorf("unexpected object remaining after overwrite and deletion: %s", name)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(object); err != nil || string(body) != fixtureStorageBody {
		t.Fatalf("host cannot read the final Storage object: %v", err)
	}
	file, err := os.Open(object)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	names := make([]byte, 65536)
	n, err := unix.Flistxattr(int(file.Fd()), names)
	if err != nil {
		t.Fatal(err)
	}
	keys := strings.FieldsFunc(string(names[:n]), func(r rune) bool { return r == 0 })
	t.Logf("%s host sees Storage xattrs %q", runtime.GOOS, keys)
	if !slices.Contains(keys, "user.supabase.content-type") || !slices.Contains(keys, "user.supabase.cache-control") {
		t.Fatal("missing Storage adapter xattr names on the host")
	}
	attrs, err := readObjectAttrs(file)
	if err != nil || attrs["content-type"] != "text/plain" || attrs["cache-control"] != "max-age=123" {
		t.Fatalf("host mount does not expose Storage metadata to the backup reader: %v", err)
	}
	fixtureStorageRead(t, ctx, dir)
}
