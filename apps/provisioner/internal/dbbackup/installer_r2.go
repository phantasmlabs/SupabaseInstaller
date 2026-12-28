package dbbackup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"supabase-manager/internal/contracts"
)

// This input is never selected by the normal local backup API. It produces
// an offline object mirror, not credentials or permission to write to R2.
const r2Format = "installer-r2-mirror-v1"

//go:embed installer_r2.cjs
var readR2 string

var r2Account = regexp.MustCompile("^[0-9a-f]{32}$")
var r2Bucket = regexp.MustCompile("^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$")
var r2Version = regexp.MustCompile("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")

type objectSource struct {
	Tenant   string `json:"tenant"`
	Bucket   string `json:"bucket"`
	Endpoint string `json:"endpoint"`
	Access   string `json:"access"`
	Secret   string `json:"secret"`
}

func r2Binding(c *pointCheck, generation string) (objectSource, error) {
	m := c.meta
	st := m.Configuration.Storage
	endpoint := "https://" + st.AccountID + ".r2.cloudflarestorage.com"
	if !m.Configuration.Services.Storage || !contracts.ValidBackupID(m.ProjectID) || st.Backend != contracts.StorageBackendR2 ||
		!r2Bucket.MatchString(st.Bucket) || !r2Account.MatchString(st.AccountID) || st.Endpoint != "" && st.Endpoint != endpoint ||
		st.AccessKeyID == "" || !st.SecretAccessKeySet {
		return objectSource{}, ErrPointChanged
	}
	env, err := pointEnv(c.private[runtimePrefix+generation+"/.env"], map[string]bool{
		"STORAGE_BACKEND": true, "STORAGE_TENANT_ID": true, "GLOBAL_S3_BUCKET": true, "GLOBAL_S3_ENDPOINT": true,
		"GLOBAL_S3_FORCE_PATH_STYLE": true, "REGION": true, "AWS_ACCESS_KEY_ID": true, "AWS_SECRET_ACCESS_KEY": true})
	if err != nil || env["STORAGE_BACKEND"] != "s3" || env["STORAGE_TENANT_ID"] != m.ProjectID || env["GLOBAL_S3_BUCKET"] != st.Bucket ||
		env["GLOBAL_S3_ENDPOINT"] != endpoint || env["GLOBAL_S3_FORCE_PATH_STYLE"] != "true" || env["REGION"] != "auto" ||
		env["AWS_ACCESS_KEY_ID"] != st.AccessKeyID || env["AWS_SECRET_ACCESS_KEY"] == "" {
		return objectSource{}, ErrPointChanged
	}
	hash := func(s string) string { d := sha256.Sum256([]byte(s)); return hex.EncodeToString(d[:]) }
	return objectSource{m.ProjectID, st.Bucket, endpoint, hash(st.AccessKeyID), hash(env["AWS_SECRET_ACCESS_KEY"])}, nil
}

func r2Path(row storageRow) string { return row.Bucket + "/" + row.Name + "/" + row.Version }

func r2Inventory(src io.Reader, system string) ([]storageRow, error) {
	scan := bufio.NewScanner(src)
	scan.Buffer(make([]byte, 4096), 1<<20)
	if !scan.Scan() || scan.Text() != "SBI_SYSTEM|"+system {
		return nil, ErrVerification
	}
	rows := []storageRow{}
	seen := map[[2]string]bool{}
	bytesLeft := pointMaxIndex
	for scan.Scan() {
		if scan.Text() == "SBI_END" {
			if scan.Scan() || scan.Err() != nil {
				return nil, ErrPointCatalog
			}
			sort.Slice(rows, func(i, j int) bool { return r2Path(rows[i]) < r2Path(rows[j]) })
			return rows, nil
		}
		raw, ok := strings.CutPrefix(scan.Text(), "SBI_POINT|")
		bytesLeft -= len(raw)
		var r storageRow
		if !ok || bytesLeft < 0 || len(rows) >= pointMaxFiles || json.Unmarshal([]byte(raw), &r) != nil ||
			!validPointPath(r.Bucket) || strings.Contains(r.Bucket, "/") || !validPointPath(r.Name) || !r2Version.MatchString(r.Version) ||
			r.Size == nil || *r.Size < 0 || *r.Size > 5<<30 || r.MIME == "" || len(r.ETag) != 34 || r.ETag[0] != '"' || r.ETag[33] != '"' || !r2Account.MatchString(r.ETag[1:33]) {
			return nil, ErrPointCatalog
		}
		key := [2]string{r.Bucket, r.Name}
		if seen[key] {
			return nil, ErrPointCatalog
		}
		seen[key] = true
		rows = append(rows, r)
	}
	return nil, ErrPointCatalog
}

// Bound SQL and object bytes travel only over pipes. Any partial frame,
// unconsumed output, timeout or nonzero child exit rejects the result.
func readDocker(ctx context.Context, args []string, stdin io.Reader, fn func(io.Reader) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = stdin
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return ErrSource
	}
	err = fn(pipe)
	if err != nil {
		cancel()
	}
	if e := cmd.Wait(); e != nil && err == nil {
		return ErrSource
	}
	return err
}

func r2Catalog(ctx context.Context, b InstallerBinding) ([]storageRow, error) {
	const query = `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL search_path=pg_catalog;
SET LOCAL statement_timeout='30s';
SELECT 'SBI_SYSTEM|' || system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery()
  AND NOT EXISTS (SELECT 1 FROM storage.s3_multipart_uploads);
` + objectRowsSQL + `;
SELECT 'SBI_END';
ROLLBACK;`
	var rows []storageRow
	err := readDocker(ctx, []string{"exec", "-i", "-u", "postgres", b.Container, "psql", "-XAtqw", "-v", "ON_ERROR_STOP=1", "-U", "supabase_admin", "-d", "postgres", "-f", "-"},
		strings.NewReader(query), func(src io.Reader) error {
			var err error
			rows, err = r2Inventory(src, b.System)
			return err
		})
	return rows, err
}

// The cache has no directory entry while data is being read. It contains
// authenticated ciphertext only, even if the process dies between passes.
type r2Mirror struct {
	source  objectSource
	binding InstallerBinding
	files   []pointFile
	keys    keys
	name    string
	cache   *os.File
}

func (r *Repository) mirror(ctx context.Context, source objectSource, b InstallerBinding, rows []storageRow, src io.Reader) (*r2Mirror, error) {
	tmp, err := os.CreateTemp(r.root, ".mirror-")
	if err != nil {
		return nil, ErrStorage
	}
	if os.Remove(tmp.Name()) != nil {
		tmp.Close()
		return nil, ErrStorage
	}
	m := &r2Mirror{source: source, binding: b, keys: r.keys, name: "sbi/r2/" + randomSuffix(), cache: tmp}
	err = r.keys.writeArchive(tmp, m.name, func(dst io.Writer) error {
		check := newPointCheck()
		for _, row := range rows {
			f := pointFile{Path: storagePrefix + source.Bucket + "/" + source.Tenant + "/" + r2Path(row), Size: *row.Size,
				Attributes: map[string]string{"content-type": row.MIME, "cache-control": row.Cache, "etag": row.ETag}}
			if row.Encoding != "" {
				f.Attributes["content-encoding"] = row.Encoding
			}
			if !validPointPath(f.Path) || check.hashFile(ctx, &f, src, dst) != nil || !pointETag(row.ETag, f.MD5) {
				return ErrPointCatalog
			}
			m.files = append(m.files, f)
		}
		if n, err := io.CopyN(io.Discard, src, 1); n != 0 || err != io.EOF {
			return ErrPointChanged
		}
		return nil
	})
	if err != nil {
		tmp.Close()
		return nil, err
	}
	return m, nil
}

func (m *r2Mirror) appendTo(ctx context.Context, check *pointCheck, index *pointIndex, tw *tar.Writer) error {
	source, err := r2Binding(check, index.Generation)
	if err != nil || source != m.source || len(m.files)+len(index.Files) > pointMaxFiles ||
		installerAssets(check, *index) != m.binding.Assets || check.meta.BackupSystemID != m.binding.System {
		return ErrPointChanged
	}
	index.Format = r2Format
	index.Files = append(index.Files, m.files...)
	if tw == nil {
		return nil
	}
	if _, err = m.cache.Seek(0, io.SeekStart); err != nil {
		return ErrStorage
	}
	return m.keys.readArchive(m.cache, m.name, func(src io.Reader) error {
		for _, f := range m.files {
			if err := tw.WriteHeader(&tar.Header{Name: f.Path, Size: f.Size, Typeflag: tar.TypeReg, Mode: 0600}); err != nil {
				return err
			}
			if _, err := io.CopyN(tw, pointReader{ctx, src}, f.Size); err != nil {
				return err
			}
		}
		if n, err := io.CopyN(io.Discard, src, 1); n != 0 || err != io.EOF {
			return ErrPointChanged
		}
		return nil
	})
}

func storageID(ctx context.Context, slug string) (string, error) {
	id, err := output(ctx, "ps", "--no-trunc", "-q", "--filter", "label=com.docker.compose.project=supabase-manager-"+slug, "--filter", "label=com.docker.compose.service=storage")
	if err != nil || !dockerID.MatchString(id) {
		return "", ErrSource
	}
	return id, nil
}

// CaptureInstallerR2 is the local offline CLI path only. The caller has
// just verified the catalog proof, PostgreSQL identity and deployment.
// Compare catalog versions again before pg_basebackup. The final authority
// is the catalog restored from that backup, never the live SELECT alone.
func (r *Repository) CaptureInstallerR2(ctx context.Context, req InstallerRequest, b InstallerBinding, dir, backup, storage string) (contracts.DatabaseBackup, error) {
	var empty contracts.DatabaseBackup
	id, err := storageID(ctx, req.Slug)
	if err != nil || id != storage || req.Status != contracts.ProjectStatusRunning || req.System != b.System || !dockerID.MatchString(b.Assets) ||
		!contracts.ValidBackupID(backup) || !dockerID.MatchString(b.Container) || !contracts.ValidBackupSlug(req.Slug) {
		return empty, ErrVerification
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return empty, ErrSource
	}
	defer root.Close()
	check := newPointCheck()
	if !generationName.MatchString(b.Generation) {
		return empty, ErrPointChanged
	}
	for _, path := range []string{"project.json", runtimePrefix + b.Generation + "/.env"} {
		if check.scanFile(ctx, root, &pointFile{Path: path}, nil) != nil {
			return empty, ErrPointChanged
		}
	}
	source, err := r2Binding(check, b.Generation)
	if err != nil || source.Tenant != req.ID || check.meta.Slug != req.Slug || check.meta.BackupSystemID != req.System ||
		check.meta.Revision != req.Revision || check.meta.Rotation != nil {
		return empty, ErrPointChanged
	}
	rows, err := r2Catalog(ctx, b)
	if err != nil {
		return empty, ErrPointCatalog
	}
	body, err := json.Marshal(map[string]any{"binding": source, "rows": rows})
	if err != nil || len(body) > pointMaxIndex {
		return empty, ErrPointChanged
	}
	var mirror *r2Mirror
	err = readDocker(ctx, []string{"exec", "-i", storage, "node", "-e", readR2}, bytes.NewReader(body), func(src io.Reader) error {
		var e error
		mirror, e = r.mirror(ctx, source, b, rows, src)
		return e
	})
	if mirror != nil {
		defer mirror.cache.Close()
	}
	if err != nil {
		return empty, ErrPointCatalog
	}
	after, err := r2Catalog(ctx, b)
	current, e := storageID(ctx, req.Slug)
	pg, image, pgErr := sourceContainer(ctx, dir, req.Slug)
	if err != nil || e != nil || current != storage || pgErr != nil || pg != b.Container || image != b.Image || !reflect.DeepEqual(rows, after) {
		return empty, ErrPointChanged
	}
	capture := contracts.DatabaseBackupRequest{BackupID: backup, ProjectID: req.ID, Slug: req.Slug, Revision: req.Revision, Scope: contracts.BackupScopeLocal}
	return r.create(ctx, capture, dir, b.Template, false, mirror)
}
