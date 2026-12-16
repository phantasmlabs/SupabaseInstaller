package projectfs

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// CheckReconcileProjectPath runs before the metadata reader or writer can
// follow a project symlink into another installation.
func (r *Root) CheckReconcileProjectPath(slug string) error {
	if _, err := r.ProjectPath(slug); err != nil {
		return err
	}
	base, err := os.OpenRoot(r.base)
	if err != nil {
		return err
	}
	defer base.Close()
	project, err := openWorkspaceDirectory(base, slug)
	if err != nil || project == nil {
		return err
	}
	defer project.Close()
	info, err := project.Lstat("project.json")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid project metadata path")
	}
	return nil
}

// CheckFreshDatabase refuses even an empty or linked PGDATA and any selected
// runtime. Neither a missing metadata file nor revision zero proves ownership.
func (r *Root) CheckFreshDatabase(slug string) error {
	if _, err := r.ProjectPath(slug); err != nil {
		return err
	}
	base, err := os.OpenRoot(r.base)
	if err != nil {
		return err
	}
	defer base.Close()
	for _, target := range [][]string{{slug, ".manager-runtime", "current"}, {slug, "volumes", "db", "data"}} {
		parent, err := openWorkspaceDirectory(base, target[:len(target)-1]...)
		if err != nil {
			return fmt.Errorf("inspect fresh database path: %w", err)
		}
		if parent == nil {
			continue
		}
		_, err = parent.Lstat(target[len(target)-1])
		_ = parent.Close()
		if err == nil {
			return errors.New("fresh initialization requires an unused target without PGDATA or a selected runtime")
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect fresh database target: %w", err)
		}
	}
	return nil
}

// InitialDatabase holds handles for one exclusive PGDATA creation. A new
// process cannot infer this authority from project metadata or disk contents.
type InitialDatabase struct {
	root *Root
	slug string
	db   *os.Root
	data *os.Root
}

// ReserveInitialDatabase runs under the project metadata lock after staging
// the official bootstrap scripts, before publishing a runtime or starting DB.
func (r *Root) ReserveInitialDatabase(slug string) (*InitialDatabase, error) {
	if err := r.CheckFreshDatabase(slug); err != nil {
		return nil, err
	}
	base, err := os.OpenRoot(r.base)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	db, err := openWorkspaceDirectory(base, slug, "volumes", "db")
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, errors.New("database bootstrap directory is missing")
	}
	if err := db.Mkdir("data", 0o700); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("reserve fresh PGDATA: %w", err)
	}
	data, err := openWorkspaceChild(db, "data")
	if err != nil || data == nil {
		_ = db.Close()
		return nil, errors.New("fresh PGDATA changed during reservation")
	}
	return &InitialDatabase{root: r, slug: slug, db: db, data: data}, nil
}

func (d *InitialDatabase) Close() {
	_ = d.data.Close()
	_ = d.db.Close()
}

// Verify checks the entire live path against the pinned directory before
// bootstrap and before either of the paired database resources is removed.
func (d *InitialDatabase) Verify() error {
	base, err := os.OpenRoot(d.root.base)
	if err != nil {
		return err
	}
	defer base.Close()
	current, err := openWorkspaceDirectory(base, d.slug, "volumes", "db", "data")
	if err != nil || current == nil {
		return errors.New("fresh PGDATA is unavailable")
	}
	defer current.Close()
	live, err := current.Stat(".")
	if err != nil {
		return err
	}
	owned, err := d.data.Stat(".")
	if err != nil || !os.SameFile(live, owned) {
		return errors.New("fresh PGDATA ownership changed")
	}
	return nil
}

// VerifyEmpty also catches a concurrent restore into the reserved directory
// while Docker was checking or reserving the companion volume.
func (d *InitialDatabase) VerifyEmpty() error {
	if err := d.Verify(); err != nil {
		return err
	}
	dir, err := d.data.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); !errors.Is(err, io.EOF) {
		return errors.New("fresh PGDATA is no longer empty")
	}
	return nil
}

// Remove only traverses children of the pinned, newly created directory.
// The final name removal is nonrecursive, even if a path changes mid-cleanup.
// Before DB startup only the empty reservation may be removed.
func (d *InitialDatabase) Remove(started bool) error {
	if err := d.Verify(); err != nil {
		return err
	}
	if started {
		dir, err := d.data.Open(".")
		if err != nil {
			return err
		}
		defer dir.Close()
		children, err := dir.Readdirnames(-1)
		if err != nil {
			return err
		}
		for _, child := range children {
			if err := d.data.RemoveAll(child); err != nil {
				return err
			}
		}
	}
	return d.db.Remove("data")
}
