//go:build integration

package hapgseed

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Exercise the upgrade independently of seed.sh, with a policy that already
// depends on the old function. Keep all test data inside the disposable seed.
func TestLiveJWTClaims(t *testing.T) {
	image := os.Getenv("HA_PG_SEED_IMAGE")
	if image == "" {
		t.Skip("supply cached HA_PG_SEED_IMAGE")
	}
	if !immutable.MatchString(image) {
		t.Fatal("expected local image ID")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	const script = `set -euo pipefail
IFS= read -r POSTGRES_PASSWORD
IFS= read -r JWT_SECRET
export POSTGRES_PASSWORD JWT_SECRET
export POSTGRES_DB=postgres POSTGRES_HOST=/var/run/postgresql PGPORT=5432 JWT_EXP=3600
/usr/local/bin/docker-entrypoint.sh postgres -c config_file=/etc/postgresql/postgresql.conf -c shared_buffers=48MB </dev/null >/dev/null 2>&1 &
pid=$!
trap 'kill -INT "$pid" 2>/dev/null || true; wait "$pid" || true' EXIT
export PGPASSWORD="$POSTGRES_PASSWORD"
sql(){ psql -XqAtw -h 127.0.0.1 -U supabase_admin -d postgres -v ON_ERROR_STOP=1 "$@"; }
until sql -c 'SELECT 1' >/dev/null 2>&1; do kill -0 "$pid"; sleep .5; done
sql`
	const policy = `
CREATE TABLE public.jwt_test (owner_id uuid PRIMARY KEY);
INSERT INTO public.jwt_test VALUES ('00000000-0000-0000-0000-000000000001'), ('00000000-0000-0000-0000-000000000002');
ALTER TABLE public.jwt_test ENABLE ROW LEVEL SECURITY;
GRANT SELECT ON public.jwt_test TO authenticated;
CREATE POLICY read_own ON public.jwt_test FOR SELECT TO authenticated USING (auth.uid()=owner_id);
`
	const checks = `
BEGIN;
SET LOCAL ROLE authenticated;
SET LOCAL request.jwt.claim.sub = '00000000-0000-0000-0000-000000000001';
SELECT owner_id FROM public.jwt_test;
SET LOCAL request.jwt.claims = '{"sub":"00000000-0000-0000-0000-000000000002"}';
SELECT owner_id FROM public.jwt_test;
SET LOCAL request.jwt.claims = '{"role":"authenticated"}';
SELECT count(*) FROM public.jwt_test;
SET LOCAL request.jwt.claims = '{"sub":""}';
SELECT count(*) FROM public.jwt_test;
SET LOCAL request.jwt.claims = '{"sub":"bad-uuid"}';
DO $$ BEGIN
  PERFORM auth.uid();
  RAISE EXCEPTION 'invalid subject accepted';
EXCEPTION WHEN invalid_text_representation THEN NULL;
END $$;
ROLLBACK;
`
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "--network=none", "--pull=never",
		"--log-driver=none", "--entrypoint", "/usr/bin/timeout", image, "75", "/bin/bash", "-c", script)
	q := sample(t)
	cmd.Stdin = strings.NewReader(q.Password + "\n" + q.JWTSecret + "\n" + policy + jwtClaims + jwtClaims + checks)
	out, err := cmd.CombinedOutput()
	const expected = "00000000-0000-0000-0000-000000000001\n00000000-0000-0000-0000-000000000002\n0\n0"
	if err != nil || strings.TrimSpace(string(out)) != expected {
		t.Fatalf("JWT/RLS migration failed: %v: %s", err, out)
	}
}
