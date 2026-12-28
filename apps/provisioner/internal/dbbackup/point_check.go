package dbbackup

import (
	"encoding/hex"
	"encoding/json"
	"path"
	"strings"

	"supabase-manager/internal/contracts"
)

type pointCatalog struct {
	objects   objectIndex
	identity  *pointIdentity
	storage   bool
	r2        bool
	prefix    string
	remaining map[string]pointFile
	totals    contracts.LocalBackupAssets
}

// Read only the required keys written by the managed dotenv renderer.
// Values in this set are either simple identifiers or opaque secrets. Do
// not expand substitutions, interpret shell syntax or log the input.
func pointEnv(data []byte, keys map[string]bool) (map[string]string, error) {
	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !keys[key] {
			continue
		}
		if _, exists := values[key]; exists {
			return nil, ErrPointChanged
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		values[key] = value
	}
	if len(values) != len(keys) {
		return nil, ErrPointChanged
	}
	return values, nil
}

func (c *pointCheck) validate(b contracts.DatabaseBackup, idx pointIndex) (*pointCatalog, error) {
	m := c.meta
	if m.ProjectID != b.ProjectID || m.Slug != b.Slug || m.Revision != b.Revision || m.Rotation != nil ||
		!m.Configuration.Services.Database || m.TemplateSHA256 != b.TemplateSHA256 || hex.EncodeToString(c.template.Sum(nil)) != b.TemplateSHA256 {
		return nil, ErrPointChanged
	}
	storage := m.Configuration.Storage
	if idx.Format != r2Format && storage.Backend != "" && storage.Backend != contracts.StorageBackendLocal {
		return nil, ErrPointChanged
	}
	rt := runtimePrefix + idx.Generation + "/"
	catalog := &pointCatalog{storage: m.Configuration.Services.Storage, remaining: make(map[string]pointFile)}
	if b.CoordinateStorage && !catalog.storage {
		return nil, ErrCoordination
	}
	catalog.totals.Files = int64(len(idx.Files))
	if idx.Format == r2Format {
		catalog.r2 = true
		if _, err := r2Binding(c, idx.Generation); err != nil || b.CoordinateStorage || m.BackupSystemID == "" || (b.SystemID != "" && b.SystemID != m.BackupSystemID) {
			return nil, ErrPointChanged
		}
		catalog.prefix = storagePrefix + storage.Bucket + "/" + b.ProjectID + "/"
	} else if catalog.storage {
		env, err := pointEnv(c.private[rt+".env"], map[string]bool{"GLOBAL_S3_BUCKET": true, "STORAGE_BACKEND": true, "STORAGE_LOCAL_PATH": true, "STORAGE_TENANT_ID": true})
		bucket := env["GLOBAL_S3_BUCKET"]
		if err != nil || env["STORAGE_BACKEND"] != "file" || env["STORAGE_LOCAL_PATH"] != "/var/lib/storage" ||
			env["STORAGE_TENANT_ID"] != b.ProjectID || (bucket != storage.Bucket && !(storage.Bucket == "" && bucket == "stub")) ||
			(bucket != "" && (!validPointPath(bucket) || strings.Contains(bucket, "/"))) {
			return nil, ErrPointChanged
		}
		catalog.prefix = storagePrefix + path.Join(bucket, b.ProjectID) + "/"
	}
	all := make(map[string]pointFile, len(idx.Files))
	managed := map[string]bool{}
	for _, f := range idx.Files {
		all[f.Path] = f
		switch {
		case strings.HasPrefix(f.Path, storagePrefix):
			if !catalog.storage || !strings.HasPrefix(f.Path, catalog.prefix) {
				return nil, ErrPointCatalog
			}
			catalog.remaining[f.Path] = f
		case strings.HasPrefix(f.Path, functionPrefix+".manager/"):
			name, _, ok := strings.Cut(strings.TrimPrefix(f.Path, functionPrefix+".manager/"), "/")
			if !ok || contracts.ValidateFunctionName(name) != nil {
				return nil, ErrPointChanged
			}
			managed[name] = true
		}
	}
	for _, required := range []string{rt + "docker-compose.yml", rt + ".env", templatePrefix + "docker-compose.yml", templatePrefix + ".env.example", templatePrefix + "volumes/db/_supabase.sql"} {
		if all[required].Size <= 0 {
			return nil, ErrPointChanged
		}
	}
	if _, ok := all[rt+".env.functions"]; !ok {
		return nil, ErrPointChanged
	}
	if m.Configuration.Services.Functions {
		keys := map[string]bool{}
		for _, v := range m.Configuration.Functions.Variables {
			if v.ValueSet {
				keys[v.Name] = true
			}
		}
		env, err := pointEnv(c.private[rt+".env.functions"], keys)
		if err != nil || all[functionPrefix+"main/index.ts"].Size <= 0 {
			return nil, ErrPointChanged
		}
		for _, v := range env {
			if v == "" {
				return nil, ErrPointChanged
			}
		}
	}
	if err := c.checkFunctions(managed, all); err != nil {
		return nil, err
	}
	catalog.totals.Functions = int64(len(managed))
	return catalog, nil
}

type pointReleases struct {
	Current  *contracts.FunctionRelease `json:"current"`
	Previous *contracts.FunctionRelease `json:"previous"`
}

// The release ID hashes the uploaded ZIP, not the extracted files. Check
// both trees independently and require the live copy to equal the active one.
func (c *pointCheck) checkFunctions(managed map[string]bool, all map[string]pointFile) error {
	releases := map[string]pointReleases{}
	for name := range managed {
		base := functionPrefix + ".manager/" + name + "/"
		var state pointReleases
		if json.Unmarshal(c.private[base+"releases/state.json"], &state) != nil || state.Current == nil ||
			strings.TrimSpace(string(c.private[base+"active"])) != state.Current.SHA256 {
			return ErrPointChanged
		}
		for _, v := range []*contracts.FunctionRelease{state.Current, state.Previous} {
			if v != nil && (!dockerID.MatchString(v.SHA256) || all[base+"releases/"+v.SHA256+"/index.ts"].Size <= 0) {
				return ErrPointChanged
			}
		}
		releases[name] = state
	}
	for key, entry := range all {
		rel, ok := strings.CutPrefix(key, functionPrefix)
		if !ok {
			continue
		}
		name, rest, _ := strings.Cut(rel, "/")
		var other string
		if name == ".manager" {
			name, rest, _ = strings.Cut(rest, "/")
			if rest == "active" || rest == "releases/state.json" {
				continue
			}
			item, ok := strings.CutPrefix(rest, "releases/")
			sha, sub, found := strings.Cut(item, "/")
			if !ok || !found {
				return ErrPointChanged
			}
			state := releases[name]
			if sha != state.Current.SHA256 {
				if state.Previous == nil || sha != state.Previous.SHA256 {
					return ErrPointChanged
				}
				continue
			}
			other = functionPrefix + name + "/" + sub
		} else if managed[name] {
			other = functionPrefix + ".manager/" + name + "/releases/" + releases[name].Current.SHA256 + "/" + rest
		} else {
			continue
		}
		if all[other].SHA256 != entry.SHA256 {
			return ErrPointChanged
		}
	}
	return nil
}

// The row set is obtained from the *restored* physical database. This binds
// the object bytes to the database boundary, not to a later live query.
type storageRow struct {
	Bucket   string
	Name     string
	Version  string
	Size     *int64
	ETag     string
	MIME     string
	Cache    string
	Encoding string
}

func (c *pointCatalog) match(row storageRow) error {
	if !c.storage || row.Size == nil || *row.Size < 0 || !validPointPath(row.Name) || !validPointPath(row.Bucket) || strings.Contains(row.Bucket, "/") ||
		(row.Version != "" && (!validPointPath(row.Version) || strings.Contains(row.Version, "/"))) {
		return ErrPointCatalog
	}
	key := c.prefix + row.Bucket + "/" + row.Name
	if row.Version != "" {
		key += "/" + row.Version
	}
	f, ok := c.remaining[key]
	if !ok || f.Size != *row.Size || !pointETag(row.ETag, f.MD5) || row.MIME == "" ||
		row.MIME != f.Attributes["content-type"] || row.Cache != f.Attributes["cache-control"] || row.Encoding != f.Attributes["content-encoding"] {
		return ErrPointCatalog
	}
	if tag := f.Attributes["etag"]; tag != "" && !pointETag(tag, f.MD5) {
		return ErrPointCatalog
	}
	if c.objects != nil {
		if err := c.objects.add(row, f); err != nil {
			return err
		}
	}
	delete(c.remaining, key)
	c.totals.Objects++
	c.totals.ObjectBytes += f.Size
	return nil
}

func pointETag(value, sum string) bool {
	return sum != "" && (value == sum || value == `"`+sum+`"`)
}

// Only prefixed JSON lines from the isolated verifier are consumed. Never
// send raw rows, psql output or object paths to Manager or the service logs.
type pointLines struct {
	catalog          *pointCatalog
	line             []byte
	start, done, bad bool
}

func (w *pointLines) Write(p []byte) (int, error) {
	// Keep draining the subprocess even after rejecting a row. Closing the
	// pipe early can strand the disposable database or mask its exit status.
	if !w.bad {
		w.bad = !w.accept(p)
	}
	return len(p), nil
}

func (w *pointLines) accept(p []byte) bool {
	for _, v := range p {
		if v != '\n' {
			if len(w.line) >= 1<<20 {
				return false
			}
			w.line = append(w.line, v)
			continue
		}
		line := string(w.line)
		w.line = w.line[:0]
		if value, ok := strings.CutPrefix(line, "SBI_JWT|"); ok {
			if !w.done || w.catalog.identity == nil || !w.catalog.identity.match(value) {
				return false
			}
			continue
		}
		if !strings.HasPrefix(line, "SBI_POINT|") {
			continue
		}
		switch line {
		case "SBI_POINT|objects", "SBI_POINT|absent":
			if w.start || line == "SBI_POINT|absent" && w.catalog.storage {
				return false
			}
			w.start = true
		case "SBI_POINT|end":
			if !w.start || w.done || len(w.catalog.remaining) != 0 {
				return false
			}
			w.done = true
		default:
			var row storageRow
			if !w.start || w.done || json.Unmarshal([]byte(strings.TrimPrefix(line, "SBI_POINT|")), &row) != nil || w.catalog.match(row) != nil {
				return false
			}
		}
	}
	return true
}

func (w *pointLines) verified(err error) error {
	if w.bad && w.done && w.catalog.identity != nil {
		return ErrVerification
	}
	if w.bad || err == nil && (!w.done || len(w.line) > 0) {
		return ErrPointCatalog
	}
	return err
}
