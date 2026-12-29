package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"supabase-manager/internal/contracts"
)

// ScaleCheckpoint retains the original request across Manager restarts.
// Current is indexed by seat A/B/C, including unchanged gateway identities.
// Held records intent before contacting either edge. Drained is committed
// atomically with the original gateway's transition to stopping.
type ScaleCheckpoint struct {
	Primary string
	Request string
	Current [3]string
	Held    string
	Drained bool
}

func (s *Store) HAScale(ctx context.Context, id string) (c ScaleCheckpoint, err error) {
	var raw, primary string
	err = s.db.QueryRowContext(ctx, "SELECT primary_id,checkpoint FROM ha_scale_batches WHERE server_id=?", id).Scan(&primary, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if json.Unmarshal([]byte(raw), &c) != nil || c.Primary != primary || c.Request == "" {
		return ScaleCheckpoint{}, ErrHAConflict
	}
	return c, nil
}

// CommitHAScale changes the checkpoint and the corresponding stop intent in
// one transaction. All verified surviving gateways must still be present.
func (s *Store) CommitHAScale(ctx context.Context, id string, before, after ScaleCheckpoint, live []contracts.HAGateway, stopApp bool) error {
	p := before.Primary
	if p == "" {
		p = after.Primary
	}
	if p == "" || len(live) == 0 || after.Primary != "" && after.Primary != p || before.Request != "" && after.Request != "" && before.Request != after.Request {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, id); err != nil {
			return err
		}
		var ok bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_primaries WHERE id=?1 AND server_id=?2 AND state='running')
 AND NOT EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=?1 AND state='switching')
 AND NOT EXISTS(SELECT 1 FROM ha_rollout_seats WHERE primary_id=?1 AND drained_id<>'')
 AND NOT EXISTS(SELECT 1 FROM ha_app_releases r JOIN ha_function_versions f USING(server_id,name,sha256) WHERE r.server_id=?2 AND f.active=0)
 AND (SELECT COUNT(*) FROM ha_gateways WHERE primary_id=?1 AND state<>'stopped')=?3`, p, id, len(live)).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrHAConflict
		}
		seen := map[string]bool{}
		for _, g := range live {
			if g.PrimaryID != p || !g.LocalOnly || g.State != "running" || seen[g.Seat] {
				return ErrHAConflict
			}
			seen[g.Seat] = true
			got, err := scanHAGateway(tx.QueryRowContext(ctx, gatewayQuery+" WHERE g.id=?", g.ID))
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(got, g) {
				return ErrHAConflict
			}
		}
		prev, _ := json.Marshal(before)
		next, _ := json.Marshal(after)
		var res sql.Result
		var err error
		switch {
		case before.Primary == "":
			res, err = tx.ExecContext(ctx, "INSERT INTO ha_scale_batches(server_id,primary_id,checkpoint) VALUES(?,?,?) ON CONFLICT DO NOTHING", id, p, string(next))
		case after.Primary == "":
			res, err = tx.ExecContext(ctx, "DELETE FROM ha_scale_batches WHERE server_id=? AND primary_id=? AND checkpoint=?", id, p, string(prev))
		default:
			res, err = tx.ExecContext(ctx, "UPDATE ha_scale_batches SET checkpoint=? WHERE server_id=? AND primary_id=? AND checkpoint=?", string(next), id, p, string(prev))
		}
		if err := haChanged(res, err); err != nil {
			return err
		}
		if !stopApp && (before.Drained || !after.Drained) {
			return nil
		}
		seat := before.Held
		if (seat != "A" && seat != "B" && seat != "C") || after.Held != seat || !after.Drained {
			return ErrHAConflict
		}
		g, err := scanHAGateway(tx.QueryRowContext(ctx, gatewayQuery+" WHERE g.id=?", before.Current[seat[0]-'A']))
		if err != nil {
			return err
		}
		if g.PrimaryID != p || g.Seat != seat || !g.LocalOnly || len(g.Apps) != 1 {
			return ErrHAConflict
		}
		if !stopApp {
			if g.State != "running" || !seen[seat] || len(live) < 2 {
				return ErrHAConflict
			}
			res, err = tx.ExecContext(ctx, "UPDATE ha_gateways SET state='stopping',updated_at_ns=? WHERE id=? AND state='running'", time.Now().UnixNano(), g.ID)
			return haChanged(res, err)
		}
		if !before.Drained || g.State != "stopped" || seen[seat] {
			return ErrHAConflict
		}
		a, err := scanHAApp(tx.QueryRowContext(ctx, appQuery+" WHERE b.id=?", g.Apps[0].ID))
		if err != nil {
			return err
		}
		if a.State == "stopping" || a.State == "stopped" {
			return nil
		}
		if a != g.Apps[0] {
			return ErrHAConflict
		}
		res, err = tx.ExecContext(ctx, "UPDATE ha_apps SET state='stopping',updated_at_ns=? WHERE id=? AND state='running'", time.Now().UnixNano(), a.ID)
		return haChanged(res, err)
	})
}
