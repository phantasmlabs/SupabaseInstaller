package authadmin

import (
	"context"
	"errors"
	"strings"

	"supabase-manager/internal/social"
)

type SocialActivity struct {
	At      string `json:"at"`
	Stage   string `json:"stage"`
	Result  string `json:"result"`
	Elapsed int64  `json:"elapsedMs"`
}

func (s *Service) RecordSocialEvent(ctx context.Context, e social.AuditEvent) error {
	if !e.Valid() {
		return errors.New("invalid social event")
	}
	source := "SELECT 1 FROM social_login WHERE project_id=? AND provider=?"
	id := e.Project
	if strings.HasPrefix(id, k3sPrefix) {
		if !s.k3sReady(ctx, id) {
			return errHAUnavailable
		}
		source = "SELECT 1 FROM k3s_social_login WHERE project_id=? AND provider=?"
	} else if strings.HasPrefix(id, "ha.") {
		id = strings.TrimPrefix(id, "ha.")
		source = "SELECT 1 FROM ha_social_login WHERE server_id=? AND provider=?"
	}
	_, err := s.store.DB().ExecContext(ctx, "INSERT INTO social_events(scope,provider,stage,result,elapsed_ms) SELECT ?,?,?,?,? WHERE EXISTS("+source+")", e.Project, e.Provider, e.Stage, e.Result, e.Elapsed, id, "social:"+e.Provider)
	return err
}

func (s *Service) socialActivity(ctx context.Context, id, provider string) ([]SocialActivity, error) {
	rows, err := s.store.DB().QueryContext(ctx, "SELECT occurred_at,stage,result,elapsed_ms FROM social_events WHERE scope=? AND provider=? ORDER BY seq DESC LIMIT 100", id, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SocialActivity{}
	for rows.Next() {
		var item SocialActivity
		if err := rows.Scan(&item.At, &item.Stage, &item.Result, &item.Elapsed); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
