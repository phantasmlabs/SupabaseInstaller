package dbbackup

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"supabase-manager/internal/contracts"
)

// Never copy the active file. A retained, fully flushed file can still be
// recycled, so each read is pinned to the container and checks both headers.
type walSource interface {
	inspectWAL(context.Context, string, contracts.DatabaseBackup, bool) (string, uint64, error)
	streamWAL(context.Context, string, []string, func(io.Reader) error) error
}

func checkWALProject(root string, b contracts.DatabaseBackup) error {
	if root == "/" || !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return ErrSource
	}
	base, err := os.OpenRoot(root)
	if err != nil {
		return ErrSource
	}
	defer base.Close()
	st, err := base.Lstat(b.Slug)
	if err != nil || !st.IsDir() {
		return ErrSource
	}
	name := filepath.Join(b.Slug, "project.json")
	st, err = base.Lstat(name)
	if err != nil || !st.Mode().IsRegular() {
		return ErrSource
	}
	f, err := base.Open(name)
	if err != nil {
		return ErrSource
	}
	defer f.Close()
	var meta struct {
		ProjectID, Slug string
		Revision        int64
	}
	if json.NewDecoder(f).Decode(&meta) != nil || meta.ProjectID != b.ProjectID || meta.Slug != b.Slug || meta.Revision < b.Revision {
		return ErrSource
	}
	return nil
}

func (Docker) inspectWAL(ctx context.Context, root string, b contracts.DatabaseBackup, force bool) (string, uint64, error) {
	if err := checkWALProject(root, b); err != nil {
		return "", 0, err
	}
	id, img, err := sourceContainer(ctx, filepath.Join(root, b.Slug), b.Slug)
	if err != nil || img != b.ImageID {
		return "", 0, ErrSource
	}
	query := func(sql string) (string, error) {
		return output(ctx, "exec", "--user", "postgres", id, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", sql)
	}
	const probe = `SELECT system_identifier,current_setting('server_version_num'),left(pg_walfile_name(pg_current_wal_insert_lsn()),8),pg_current_wal_flush_lsn()
 FROM pg_control_system() WHERE NOT pg_is_in_recovery()
 AND current_setting('data_directory')='/var/lib/postgresql/data'
 AND current_setting('wal_level') IN ('replica','logical')
 AND pg_size_bytes(current_setting('wal_segment_size'))=16777216
 AND current_setting('wal_block_size')::int=8192`
	prefix := fmt.Sprintf("%s|%d|%08X|", b.SystemID, b.PostgresVersion, b.Timeline)
	read := func() (uint64, error) {
		info, err := query(probe)
		if err != nil || !strings.HasPrefix(info, prefix) {
			return 0, ErrSource
		}
		flush, err := lsnValue(strings.TrimPrefix(info, prefix))
		if err != nil {
			return 0, ErrSource
		}
		return flush / segmentSize, nil
	}
	closed, err := read()
	if err != nil {
		return "", 0, err
	}
	if force {
		// Only the administrator's explicit switch action requests a WAL switch.
		if _, err = query("SELECT pg_switch_wal()"); err != nil {
			return "", 0, ErrSource
		}
		closed, err = read()
	}
	return id, closed, err
}

func (Docker) streamWAL(ctx context.Context, id string, names []string, consume func(io.Reader) error) error {
	const script = `set -eu
cd /var/lib/postgresql/data/pg_wal
for name do
  if [ ! -f "$name" ] || [ -L "$name" ]; then printf '%s' '-'; exit 0; fi
  printf '+'
  cat "$name"
  head -c 40 "$name"
done`
	args := append([]string{"/bin/sh", "-ec", script, "wal"}, names...)
	return fromContainer(ctx, id, args, func(src io.Reader) error {
		for range names {
			var marker [1]byte
			if _, err := io.ReadFull(src, marker[:]); err != nil {
				return ErrSource
			}
			if marker[0] == '-' {
				return ErrWALGap
			}
			if marker[0] != '+' {
				return ErrSource
			}
			if err := consume(src); err != nil {
				return err
			}
		}
		return nil
	})
}
