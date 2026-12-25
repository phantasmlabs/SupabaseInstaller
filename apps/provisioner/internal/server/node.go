package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

type owner struct {
	Node, Project, Slug, Name    string
	Installed, Deleting, Deleted bool
}
type claim struct {
	owner                      owner
	physical, filename         string
	metadata                   projectfs.Metadata
	fresh, install, managedTLS bool
}
type claimKey struct{}

func claimFrom(r *http.Request) *claim { c, _ := r.Context().Value(claimKey{}).(*claim); return c }

var projectIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Use an opaque Compose name as well as an isolated directory. Two Managers
// choosing the same public slug cannot accidentally reuse each other's
// containers, networks or volumes. Certificate rotation keeps this name.
func physicalSlug(node, id, slug string) string {
	return contracts.RemoteProjectSlug(node, id, slug)
}

// NewNodeRuntime is mounted only behind nodeapi's pinned mTLS listener.
// There is no Bearer-authenticated or public fallback on the Agent port.
func NewNodeRuntime(options Options, node string, managedTLS bool) http.Handler {
	_, routes := projectRoutes(options)
	registerBackups(routes, options)
	routes.HandleFunc("POST "+nodeapi.MigrateIdentityPath, migrateBackupIdentity(options))
	root := options.ProjectFS
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || !nodeidentity.ValidName(node) || node == "local" || r.Header.Get(nodeapi.IDHeader) != node || r.Header.Get(nodeapi.TopologyHeader) != "1" || r.URL.RawPath != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		id, slug := r.Header.Get(nodeapi.ProjectHeader), r.Header.Get(nodeapi.SlugHeader)
		w.Header().Set(nodeapi.ProjectHeader, id)
		w.Header().Set(nodeapi.SlugHeader, slug)
		w.Header().Set(nodeapi.TopologyHeader, "1")
		if _, err := root.ProjectPath(slug); err != nil {
			denyProject(w)
			return
		}
		if r.URL.Path == nodeapi.StagePath {
			if !managedTLS || r.Method != http.MethodPost {
				denyProject(w)
				return
			}
			// Certificate staging for a new draft happens before its ID is allocated.
			if id == "" {
				routes.ServeHTTP(w, r)
				return
			}
		}
		if !projectIDPattern.MatchString(id) {
			denyProject(w)
			return
		}
		c, unlock, err := lockClaim(root, node, id, slug)
		if err != nil {
			if errors.Is(err, syscall.EWOULDBLOCK) && r.Method == http.MethodPost && r.URL.Path == "/internal/v1/projects/"+slug+"/workspace/cleanup" {
				writeError(w, 409, "WORKSPACE_BUSY", "Project lock is held")
				return
			}
			if errors.Is(err, syscall.EWOULDBLOCK) && r.Method == http.MethodPost && r.URL.Path == nodeapi.MigrateIdentityPath {
				writeError(w, 503, "BACKUP_BUSY", "Project lock is held")
				return
			}
			denyProject(w)
			return
		}
		defer unlock()
		c.managedTLS = managedTLS
		c.install = r.Header.Get(nodeapi.InstallHeader) == "1"
		path := r.URL.Path
		if strings.HasPrefix(path, "/internal/v1/backups") && !nodeapi.BackupRoute(r, id) {
			denyProject(w)
			return
		}
		if c.owner.Deleted || c.owner.Deleting || !c.owner.Installed {
			if path != "/internal/v1/projects/lifecycle" && !(c.install && path == "/internal/v1/projects/reconcile" && !c.owner.Deleted && !c.owner.Deleting) {
				denyProject(w)
				return
			}
		}
		r = r.WithContext(context.WithValue(r.Context(), claimKey{}, c))
		if strings.HasPrefix(path, nodeapi.AuthPrefix+"/") {
			serveAuth(w, r, root, c.metadata)
			return
		}
		// Path-based operations (including streamed archives) must match the
		// original logical slug before translation to the private Compose name.
		const prefix = "/internal/v1/projects/"
		if rest, ok := strings.CutPrefix(path, prefix); ok && strings.Contains(rest, "/") {
			logical, suffix, _ := strings.Cut(rest, "/")
			if logical != slug || !(strings.HasPrefix(suffix, "functions/") || suffix == "functions" || suffix == "workspace/cleanup" || (suffix == "auth/login-report" && r.Method == http.MethodGet)) ||
				strings.Contains(suffix, "..") || strings.Contains(suffix, "//") {
				denyProject(w)
				return
			}
			u := *r.URL
			u.Path = prefix + c.physical + "/" + suffix
			r.URL = &u
		}
		routes.ServeHTTP(w, r)
	})
}
func denyProject(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "TARGET_MISMATCH", "Project target unavailable")
}

var errTarget = errors.New("project target mismatch")

// The lock is outside both the project and its metadata lock. Keep it through
// the backend call, including rollback, deletion and the final owner update.
func lockClaim(root *projectfs.Root, node, id, slug string) (*claim, func(), error) {
	physical := physicalSlug(node, id, slug)
	dir := filepath.Join(root.BasePath(), ".node-bindings")
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, nil, err
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return nil, nil, errTarget
	}
	base := filepath.Join(dir, physical)
	f, err := os.OpenFile(base+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, nil, err
	}
	unlock := func() { f.Close() }
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		unlock()
		return nil, nil, err
	}
	c := &claim{physical: physical, filename: base + ".json"}
	if err = c.load(root, node, id, slug); err != nil {
		unlock()
		return nil, nil, err
	}
	return c, unlock, nil
}

func (c *claim) load(root *projectfs.Root, node, id, slug string) error {
	path, err := root.ProjectPath(c.physical)
	if err != nil {
		return err
	}
	st, pathErr := os.Lstat(path)
	missing := errors.Is(pathErr, os.ErrNotExist)
	if !missing && (pathErr != nil || !st.IsDir()) {
		return errTarget
	}
	info, err := os.Lstat(c.filename)
	if errors.Is(err, os.ErrNotExist) && missing {
		c.fresh = true
		c.owner = owner{Node: node, Project: id, Slug: slug}
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return errTarget
	}
	raw, err := os.ReadFile(c.filename)
	if err != nil || json.Unmarshal(raw, &c.owner) != nil || c.owner.Node != node || c.owner.Project != id || c.owner.Slug != slug || c.owner.Name == "" {
		return errTarget
	}
	if c.owner.Deleted {
		return nil
	}
	if missing && c.owner.Deleting {
		// The previous delete removed its data but the acknowledgement was lost.
		c.owner.Deleted = true
		return c.persist()
	}
	if missing && c.owner.Installed {
		return errTarget
	}
	if info, err := os.Lstat(filepath.Join(path, "project.json")); err == nil && !info.Mode().IsRegular() {
		return errTarget
	}
	metadata, err := root.Metadata(c.physical)
	if errors.Is(err, projectfs.ErrNotFound) && !c.owner.Installed {
		return nil
	}
	// Reconcile records failed initial attempts before the first successful
	// publication has assigned metadata.ProjectID. Only the existing pending
	// owner can retry or remove that incomplete installation.
	if err == nil && !c.owner.Installed && metadata.ProjectID == "" && metadata.ProjectName == "" && metadata.Slug == c.physical && metadata.Revision == 0 {
		return nil
	}
	if err != nil || metadata.ProjectID != id || metadata.Slug != c.physical || metadata.ProjectName != c.owner.Name {
		return errTarget
	}
	c.metadata = metadata
	return nil
}

func (c *claim) persist() error {
	dir := filepath.Dir(c.filename)
	f, err := os.CreateTemp(dir, ".owner-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(c.owner); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), c.filename); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

// Bind after the existing strict typed decoder. Never rewrite a ZIP stream
// or parse an unbounded body to discover the destination.
func bindProjectInput(r *http.Request, v any) error {
	c := claimFrom(r)
	if c == nil {
		return nil
	}
	var id, name string
	var slug *string
	var config *contracts.ProjectConfiguration
	switch in := v.(type) {
	case *contracts.ReconcileProjectRequest:
		if in.OperationID == "" || in.ProjectName == "" {
			return errTarget
		}
		id, slug, name, config = in.ProjectID, &in.Slug, in.ProjectName, &in.Configuration
	case *contracts.AuthKeysReconcileRequest:
		id, slug, name, config = in.Request.ProjectID, &in.Request.Slug, in.Request.ProjectName, &in.Request.Configuration
	case *contracts.RotateDatabasePasswordRequest:
		id, slug, name, config = in.ProjectID, &in.Slug, in.ProjectName, &in.Configuration
	case *contracts.ConfirmDatabasePasswordRotationRequest:
		id, slug = in.ProjectID, &in.Slug
	case *contracts.InspectProjectRequest:
		id, slug = in.ProjectID, &in.Slug
	case *contracts.LifecycleRequest:
		id, slug, name = in.ProjectID, &in.Slug, in.ProjectName
		if c.fresh && r.Header.Get(nodeapi.UninstalledHeader) != "1" {
			return errTarget
		}
		if ((c.fresh || c.owner.Deleting || c.owner.Deleted) && in.Action != contracts.LifecycleDeleteData) ||
			(!c.owner.Installed && in.Action != contracts.LifecycleDeleteRuntime && in.Action != contracts.LifecycleDeleteData) {
			return errTarget
		}
		if in.Action == contracts.LifecycleDeleteData && (name == "" || (!c.fresh && name != c.owner.Name) || in.ConfirmProjectName != name) {
			return errTarget
		}
	default:
		// Other typed routes carry the bound slug in the URL or stage TLS.
		return nil
	}
	if id != c.owner.Project || *slug != c.owner.Slug || (config != nil && config.Network.ManagedTLS != nil && !c.managedTLS) {
		return errTarget
	}
	if lifecycle, ok := v.(*contracts.LifecycleRequest); ok && lifecycle.Action == contracts.LifecycleDeleteData && !c.owner.Deleted {
		// An install rejected before reconcile has no on-disk project. Record
		// deletion there without issuing any Docker or proxy commands.
		c.owner.Name = name
		c.owner.Deleting = true
		c.owner.Deleted = c.fresh
		if err := c.persist(); err != nil {
			return err
		}
	} else if c.fresh {
		if !c.install || r.URL.Path != "/internal/v1/projects/reconcile" || name == "" {
			return errTarget
		}
		c.owner.Name = name
		if err := c.persist(); err != nil {
			return err
		}
	} else if name != "" && name != c.owner.Name {
		return errTarget
	}
	*slug = c.physical
	return nil
}

// PrepareNodeBackup is a host-only command. Take the same binding lock as
// runtime requests, without running project startup recovery in a second process.
func PrepareNodeBackup(ctx context.Context, root, node, id, slug string) error {
	if !contracts.ValidBackupID(id) || !contracts.ValidBackupSlug(slug) || !nodeidentity.ValidName(node) || node == "local" {
		return errTarget
	}
	physical := physicalSlug(node, id, slug)
	base := filepath.Join(root, ".node-bindings", physical)
	f, err := os.OpenFile(base+".lock", os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return errTarget
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errTarget
	}
	var o owner
	raw, err := os.ReadFile(base + ".json")
	if err != nil || json.Unmarshal(raw, &o) != nil || o.Node != node || o.Project != id || o.Slug != slug || !o.Installed || o.Deleted || o.Deleting {
		return errTarget
	}
	return dbbackup.Prepare(ctx, root, physical)
}
