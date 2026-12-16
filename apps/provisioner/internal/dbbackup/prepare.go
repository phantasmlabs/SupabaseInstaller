package dbbackup

import (
	"context"
	"path/filepath"

	"supabase-manager/internal/contracts"
)

// Prepare grants the container's OS postgres user local socket replication.
// It is only reachable by an explicit admin command, never over HTTP. Leave
// any nonstandard local replication policy for the operator to review.
func Prepare(ctx context.Context, root, slug string) error {
	if !contracts.ValidBackupSlug(slug) || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return ErrSource
	}
	id, _, err := sourceContainer(ctx, filepath.Join(root, slug), slug)
	if err != nil {
		return err
	}
	const prepare = `set -eu
file=/etc/postgresql/pg_hba.conf
test -f "$file" && test ! -L "$file" || exit 1
query() {
  psql -XAtqw -v ON_ERROR_STOP=1 -U supabase_admin -d postgres -c "$1"
}
test "$(query "SELECT current_setting('hba_file') WHERE current_setting('server_version_num')::int / 10000 = 17 AND NOT pg_is_in_recovery() AND current_setting('data_directory')='/var/lib/postgresql/data'")" = "$file"
test "$(query 'SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL')" = 0
count=$(query "SELECT count(*) FROM pg_hba_file_rules WHERE type='local' AND 'replication'=ANY(database)")
if [ "$count" = 0 ]; then
  printf '\nlocal replication postgres peer\n' >> "$file"
elif [ "$count" != 1 ] || ! grep -Eq '^local[[:space:]]+replication[[:space:]]+postgres[[:space:]]+peer[[:space:]]*$' "$file"; then
  exit 1
fi
test "$(query 'SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL')" = 0
test "$(query 'SELECT pg_reload_conf()')" = t
`
	if _, err := output(ctx, "exec", "--user", "postgres", id, "/bin/sh", "-ec", prepare); err != nil {
		return ErrReplication
	}
	return nil
}
