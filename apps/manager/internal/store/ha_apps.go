package store

import (
	"context"
	"database/sql"
	"time"

	"supabase-manager/internal/contracts"
)

// Resolve the original node from the immutable manifest, never from a request.
const appQuery = "SELECT " + serverColumns + `,b.id,b.primary_id,b.seat,b.state,b.require_jwt,b.auth_count,COALESCE(o.api,''),COALESCE(o.site,''),COALESCE(o.egress,''),COALESCE(o.manual_linking,0),b.storage_count,b.supavisor_count,b.storage_backend,b.rest_count,b.functions_count,b.created_at_ns,b.updated_at_ns,r.seed_id,r.dcs_id,p.system_id,p.workspace_id,p.manifest_sha256` + serverFrom + `
 JOIN ha_primaries r ON r.server_id=s.id
 JOIN ha_seeds p ON p.id=r.seed_id AND p.server_id=s.id
 JOIN ha_apps b ON b.primary_id=r.id LEFT JOIN ha_auth_origins o ON o.app_id=b.id`

func scanHAApp(row interface{ Scan(...any) error }) (contracts.HAApp, error) {
	var b contracts.HAApp
	var created, updated int64
	server, _, err := scanHAServer(row, &b.ID, &b.PrimaryID, &b.Seat, &b.State, &b.RequireJWT, &b.Auth, &b.AuthAPI, &b.AuthSite, &b.AuthEgress, &b.AuthManualLinking, &b.Storage, &b.Supavisor, &b.StorageBackendSHA256, &b.Rest, &b.Functions, &created, &updated, &b.SeedID, &b.DCSID, &b.SystemID, &b.WorkspaceID, &b.ManifestSHA256)
	if err != nil {
		return contracts.HAApp{}, err
	}
	if (b.Seat != "A" && b.Seat != "B" && b.Seat != "C") || !contracts.ValidPGSystemID(b.SystemID) || server.ManifestSHA256 != b.ManifestSHA256 {
		return contracts.HAApp{}, ErrHAConflict
	}
	m := server.Members[b.Seat[0]-'A']
	if b.Rest == 0 && b.Functions == 0 {
		b.Rest, b.Functions = m.Replicas["postgrest"], m.Replicas["functions"]
	}
	if !validAppCounts(b, m.Replicas) {
		return contracts.HAApp{}, ErrHAConflict
	}
	b.ServerID, b.NodeID = server.ID, server.Members[b.Seat[0]-'A'].NodeID
	b.CreatedAt, b.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	return b, nil
}

func (s *Store) HAApp(ctx context.Context, id string) (contracts.HAApp, error) {
	return scanHAApp(s.db.QueryRowContext(ctx, appQuery+" WHERE b.id=?", id))
}

func (s *Store) HAApps(ctx context.Context) ([]contracts.HAApp, error) {
	rows, err := s.db.QueryContext(ctx, appQuery+" WHERE b.state<>'stopped' ORDER BY b.created_at_ns DESC,b.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HAApp{}
	for rows.Next() {
		b, err := scanHAApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func validAppCounts(b contracts.HAApp, replicas map[string]int) bool {
	return (!b.AuthManualLinking || b.AuthAPI != "") && contracts.ValidAuthOrigins(b.Auth, b.AuthAPI, b.AuthSite, b.AuthEgress) && b.Rest >= 1 && b.Rest <= replicas["postgrest"] && b.Functions >= 1 && b.Functions <= replicas["functions"]
}

func checkAppInputs(ctx context.Context, tx *sql.Tx, b contracts.HAApp) error {
	if b.Rest < 1 || b.Functions < 1 {
		return ErrHAConflict
	}
	server, _, err := readHAServer(ctx, tx, b.ServerID)
	if err != nil {
		return err
	}
	m := server.Members[b.Seat[0]-'A']
	if !b.MatchesServices(m.Replicas) || server.State != "prepared" || !validAppCounts(b, m.Replicas) {
		return ErrHAConflict
	}
	// Use exactly the same allocation, trust and DCS freshness checks that
	// guard a new replica.
	return checkStandbyInputs(ctx, tx, contracts.HAStandby{ID: b.ID, ServerID: b.ServerID, PrimaryID: b.PrimaryID,
		DCSID: b.DCSID, SeedID: b.SeedID, WorkspaceID: b.WorkspaceID, SystemID: b.SystemID,
		ManifestSHA256: b.ManifestSHA256, CreatedAt: b.CreatedAt, Seat: b.Seat, NodeID: b.NodeID})
}

func (s *Store) BeginHAApp(ctx context.Context, b contracts.HAApp, replicas [2]string, writers []string) error {
	return s.BeginHAAppWithFunctions(ctx, b, replicas, writers, nil)
}

func (s *Store) BeginHAAppWithFunctions(ctx context.Context, b contracts.HAApp, replicas [2]string, writers []string, selected []contracts.HAFunctionVersion) error {
	if !haID.MatchString(b.ID) || b.ID == b.PrimaryID || b.ID == b.ServerID || b.ID == b.SeedID ||
		b.ID == b.DCSID || b.ID == b.WorkspaceID || (b.Seat != "A" && b.Seat != "B" && b.Seat != "C") || b.State != "starting" ||
		!validNodeTime(b.CreatedAt) || !b.CreatedAt.Equal(b.UpdatedAt) || b.CreatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, b.ServerID); err != nil {
			return err
		}
		if err := checkAppInputs(ctx, tx, b); err != nil {
			return err
		}
		if b.RequireJWT != (len(selected) > 0) {
			return ErrHAConflict
		}
		if err := checkHAFunctions(ctx, tx, b.ServerID, selected); err != nil {
			return err
		}
		// Close the gap between remote verification and acquiring the writer pins.
		server, _, err := readHAServer(ctx, tx, b.ServerID)
		if err != nil {
			return err
		}
		index := 0
		for _, m := range server.Members {
			if m.Ports["writer"] <= 0 {
				continue
			}
			if index >= len(writers) || writers[index] == b.ID {
				return ErrHAConflict
			}
			var matches bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_writers WHERE primary_id=? AND seat=? AND state='running' AND id=? AND updated_at_ns<=?)`, b.PrimaryID, m.Seat, writers[index], b.CreatedAt.UnixNano()).Scan(&matches); err != nil {
				return err
			}
			if !matches {
				return ErrHAConflict
			}
			index++
		}
		if index < 2 || index != len(writers) {
			return ErrHAConflict
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM ha_standbys WHERE primary_id=? AND state='running'
 AND ((seat='B' AND id=?) OR (seat='C' AND id=?))`, b.PrimaryID, replicas[0], replicas[1]).Scan(&count); err != nil {
			return err
		}
		if count != 2 || b.ID == replicas[0] || b.ID == replicas[1] {
			return ErrHAConflict
		}
		if (b.AuthManualLinking && b.AuthAPI == "") || !contracts.ValidAuthOrigins(b.Auth, b.AuthAPI, b.AuthSite, b.AuthEgress) {
			return ErrHAConflict
		}
		if b.Auth > 0 {
			var conflict bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_apps a LEFT JOIN ha_auth_origins o ON o.app_id=a.id
 WHERE a.primary_id=? AND a.auth_count>0 AND a.state<>'stopped' AND (COALESCE(o.api,'')<>? OR COALESCE(o.site,'')<>? OR COALESCE(o.egress,'')<>? OR COALESCE(o.manual_linking,0)<>?))`, b.PrimaryID, b.AuthAPI, b.AuthSite, b.AuthEgress, b.AuthManualLinking).Scan(&conflict)
			if err != nil {
				return err
			}
			if conflict {
				return ErrHAConflict
			}
			if b.AuthAPI != "" {
				var host string
				if err = tx.QueryRowContext(ctx, "SELECT http_host FROM ha_servers WHERE id=?", b.ServerID).Scan(&host); err != nil || b.AuthAPI != "https://"+host {
					return ErrHAConflict
				}
			}
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO ha_apps(id,primary_id,seat,state,created_at_ns,updated_at_ns,require_jwt,auth_count,storage_count,supavisor_count,storage_backend,rest_count,functions_count)
 VALUES(?,?,?,'starting',?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
			b.ID, b.PrimaryID, b.Seat, b.CreatedAt.UnixNano(), b.UpdatedAt.UnixNano(), b.RequireJWT, b.Auth, b.Storage, b.Supavisor, b.StorageBackendSHA256, b.Rest, b.Functions)
		if err := haChanged(result, err); err != nil {
			return err
		}
		if b.AuthAPI != "" {
			_, err = tx.ExecContext(ctx, "INSERT INTO ha_auth_origins(app_id,api,site,egress,manual_linking) VALUES(?,?,?,?,?)", b.ID, b.AuthAPI, b.AuthSite, b.AuthEgress, b.AuthManualLinking)
		}
		return err
	})
}

func (s *Store) UpdateHAApp(ctx context.Context, before, after contracts.HAApp) error {
	if !validNodeTime(after.UpdatedAt) || after.UpdatedAt.Before(before.UpdatedAt) || after.UpdatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	switch {
	case before.State == "starting" && after.State == "running":
	case (before.State == "starting" || before.State == "running") && after.State == "stopping":
	case before.State == "stopping" && after.State == "stopped":
	default:
		return ErrHAConflict
	}
	expected := before
	expected.State, expected.UpdatedAt = after.State, after.UpdatedAt
	if expected != after {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		current, err := scanHAApp(tx.QueryRowContext(ctx, appQuery+" WHERE b.id=?", before.ID))
		if err != nil {
			return err
		}
		before.CreatedAt, before.UpdatedAt = before.CreatedAt.UTC(), before.UpdatedAt.UTC()
		if current != before {
			return ErrHAConflict
		}
		if after.State == "running" {
			// A handoff can start while the last application health check is in flight.
			var switching bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ha_switches WHERE primary_id=? AND state='switching')`, after.PrimaryID).Scan(&switching); err != nil {
				return err
			}
			if switching {
				return ErrHAConflict
			}

			if err := checkAppInputs(ctx, tx, after); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE ha_apps SET state=?,updated_at_ns=? WHERE id=? AND state=? AND updated_at_ns=?`, after.State, after.UpdatedAt.UnixNano(), before.ID, before.State, before.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}
