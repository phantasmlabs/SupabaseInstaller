//go:build integration

package hatruststore

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
)

func TestPostgresRotationDocker(t *testing.T) {
	if os.Getenv("HA_PG_ROTATION_LIVE") != "1" {
		t.Skip("requires cached PG17 image")
	}
	runPostgresContainer(t, "TestPostgresRotationChild")
}

func TestPostgresRotationChild(t *testing.T) {
	if os.Getenv("HA_PG_RELOAD_CHILD") != "1" {
		t.Skip("isolated container only")
	}
	ctx := t.Context()
	root := t.TempDir()
	var seats [3]PostgresSeat
	now := time.Now().UTC().Truncate(time.Second)
	for gen, at := range []time.Time{now.Add(-time.Hour), now} {
		r := request(t, at)
		r.ID = strings.Repeat(fmt.Sprint(gen+1), 32)
		keys, err := hapki.Issue(r.Scope, at)
		must(t, err)
		defer keys.Clear()
		sql, err := hapki.IssuePostgres(r.Scope, at)
		must(t, err)
		for i := range seats {
			r.Seat = string(rune('A' + i))
			r.NodeID = "node-" + strings.ToLower(r.Seat)
			r.Files = maps.Clone(keys.Members[i].Etcd)
			maps.Copy(r.Files, keys.Members[i].Patroni)
			maps.Copy(r.Files, sql[i])
			r.SHA256 = contracts.HATrustDigest(r.Files)
			must(t, Apply(ctx, root, r))
			s := &seats[i]
			if gen == 0 {
				s.Pair.Current = as(r, "check")
				continue
			}
			s.Pair.Next = as(r, "check")
			s.Root = root
			s.Pair.Action = "check"
			s.Pair.Digest, err = StageRotation(ctx, root, s.Pair.Current, s.Pair.Next)
			must(t, err)
		}
	}
	for i := range seats {
		s := &seats[i]
		pg := &s.Runtime
		pg.Dir = t.TempDir()
		pg.Endpoint = netip.MustParseAddrPort(fmt.Sprintf("127.0.0.1:%d", 15432+i))
		dir := filepath.Join(pg.Dir, "tls")
		must(t, os.Mkdir(dir, 0700))
		must(t, WithReloadFiles(ctx, root, s.Pair, CurrentOnly, func(files map[string][]byte) error {
			for _, n := range contracts.HAPostgresTrustFiles {
				must(t, os.WriteFile(filepath.Join(dir, n), files[n], 0600))
			}
			return nil
		}))
		db := filepath.Join(pg.Dir, "db")
		must(t, exec.CommandContext(ctx, "cp", "-a", "/tmp/db", db).Run())
		opts := fmt.Sprintf("-k /tmp -p %d -c ssl=on -c ssl_key_file=%s/pg-server.key -c ssl_cert_file=%s/pg-server.crt", pg.Endpoint.Port(), dir, dir)
		must(t, exec.CommandContext(ctx, "pg_ctl", "-D", db, "-o", opts, "-l", pg.Dir+"/postgres.log", "-w", "start").Run())
		defer exec.Command("pg_ctl", "-D", db, "-m", "fast", "-w", "stop").Run()
		pg.Signal = func(ctx context.Context) error { return exec.CommandContext(ctx, "pg_ctl", "-D", db, "reload").Run() }
	}
	// Simulate interruption after seat A acquired the second root.
	s := seats[0]
	must(t, ReloadPostgres(ctx, root, s.Pair, CurrentOnly, CurrentOverlap, s.Runtime))
	changed := seats
	count := 0
	changed[1].Runtime.Signal = func(ctx context.Context) error {
		count++
		if err := seats[1].Runtime.Signal(ctx); err != nil {
			return err
		}
		if count == 2 {
			return errUnavailable
		}
		return nil
	}
	r, err := RotatePostgres(ctx, changed, NextOnly)
	if err == nil || !r.Restored || r.Initial != 1 || r.Verified != 1 || count != 4 {
		t.Fatalf("restore %+v %v %d", r, err, count)
	}
	for _, test := range []struct {
		goal       ReloadPhase
		start, end int
	}{{NextOnly, 1, 9}, {NextOnly, 9, 9}, {CurrentOnly, 9, 0}} {
		r, err = RotatePostgres(ctx, seats, test.goal)
		if err != nil || r.Initial != test.start || r.Verified != test.end {
			t.Fatalf("rotate %+v %v", r, err)
		}
	}
}
