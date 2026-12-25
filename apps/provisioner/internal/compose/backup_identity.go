package compose

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"supabase-manager/apps/provisioner/internal/dbidentity"
)

// EnsureBackupIdentity enrolls only from an authenticated Manager request.
// Never initialize a missing binding from a backup or its archived dotenv.
func (r *Runner) EnsureBackupIdentity(ctx context.Context, project ProjectRef, projectID, secret, previous string) (string, error) {
	args, err := r.psqlArgs(project)
	if err != nil {
		return "", err
	}
	return r.ensureBackupIdentity(ctx, project, projectID, secret, previous, args)
}

// MigrateBackupIdentity pins both queries to the same inspected container.
// A restart or replacement must not redirect enrollment to a different DB.
func (r *Runner) MigrateBackupIdentity(ctx context.Context, container, slug, projectID, secret, previous string) (string, error) {
	args := []string{"exec", "-i", container, "psql", "-v", "ON_ERROR_STOP=1", "-U", "supabase_admin", "-d", "postgres"}
	return r.ensureBackupIdentity(ctx, ProjectRef{Slug: slug}, projectID, secret, previous, args)
}

func (r *Runner) ensureBackupIdentity(ctx context.Context, project ProjectRef, projectID, secret, previous string, args []string) (string, error) {
	input, ok := r.executor.(InputExecutor)
	if project.Writer != nil || !ok {
		return "", errLocalDatabase
	}
	if err := r.checkDatabaseConfigOwner(ctx, project.Slug, projectID); err != nil {
		return "", err
	}
	failure := errors.New("database backup identity verification failed")
	raw, err := r.executor.Run(ctx, "docker", append(args, "-XAtw", "-c", "SELECT system_identifier FROM pg_catalog.pg_control_system()"), nil)
	system := strings.TrimSpace(string(raw))
	binding := dbidentity.Binding(secret, projectID, project.Slug, system)
	if err != nil || binding == "" || previous != "" && previous != system {
		return "", failure
	}
	// Only generated hex, a validated decimal identifier and a boolean enter SQL.
	// Re-read the persisted setting under the lock, including concurrent enrollment.
	var salt [16]byte
	rand.Read(salt[:])
	nonce := fmt.Sprintf("%x", salt)
	expected := sha256.Sum256([]byte(nonce + ":" + secret))
	statement := fmt.Sprintf(`SET LOCAL search_path=pg_catalog;
SET LOCAL lock_timeout='5s';
SET LOCAL statement_timeout='15s';
LOCK TABLE pg_db_role_setting IN SHARE ROW EXCLUSIVE MODE;
DO $sbi$
DECLARE
 legacy text := current_setting('app.settings.jwt_secret',true);
 existing text;
BEGIN
 existing := (SELECT substr(v,length('sbi.jwt_binding_v1=')+1)
   FROM pg_db_role_setting s, unnest(s.setconfig) v
   WHERE setdatabase=(SELECT oid FROM pg_database WHERE datname='postgres')
     AND setrole=0 AND starts_with(v,'sbi.jwt_binding_v1='));
 IF pg_is_in_recovery() OR (SELECT system_identifier::text FROM pg_control_system()) <> '%s'
    OR (legacy IS NOT NULL AND encode(sha256(convert_to('%s:'||legacy,'UTF8')),'hex') <> '%x')
    OR EXISTS (SELECT FROM pg_db_role_setting s, unnest(s.setconfig) v
       WHERE setdatabase=(SELECT oid FROM pg_database WHERE datname='postgres')
         AND setrole=0 AND starts_with(v,'app.settings.jwt_secret=')
         AND substr(v,length('app.settings.jwt_secret=')+1) IS DISTINCT FROM legacy)
    OR current_setting('sbi.jwt_binding_v1',true) IS DISTINCT FROM existing
    OR (existing IS NOT NULL AND existing <> '%s')
    OR (existing IS NULL AND %t) THEN
   RAISE EXCEPTION 'database identity conflict';
 END IF;
 IF existing IS NULL THEN
   ALTER DATABASE postgres SET sbi.jwt_binding_v1 TO '%s';
 END IF;
END
$sbi$;
SELECT 'SBI_BOUND';
`, system, nonce, expected, binding, previous != "", binding)
	out, err := input.RunInput(ctx, "docker", append(args, "-XqAtw", "-1", "-f", "-"), nil, []byte(statement))
	if err != nil || strings.TrimSpace(string(out)) != "SBI_BOUND" {
		return "", failure
	}
	return system, nil
}
