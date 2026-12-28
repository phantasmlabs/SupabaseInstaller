package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"supabase-manager/internal/contracts"
)

func BackupErrorMessage(code string) string {
	if msg, _ := canonicalProvisionerError("/internal/v1/backups", code); msg != "" {
		return msg
	}
	return "Database backup failed. Check the local Provisioner and repository."
}

func (c *Client) BackupsEnabled(ctx context.Context) (bool, error) {
	enabled, _, err := c.BackupCapabilities(ctx)
	return enabled, err
}

func (c *Client) BackupCapabilities(ctx context.Context) (enabled, localPoints bool, err error) {
	features, err := c.BackupFeatures(ctx)
	return features.Enabled, features.LocalPoints, err
}

type BackupFeatures struct {
	RestoreCopy         bool
	Enabled             bool
	LocalPoints         bool
	StorageCoordination bool
}

// Each optional capability needs an explicit JSON true from the same probe.
// A legacy response remains sufficient for the features it advertises.
func (c *Client) BackupFeatures(ctx context.Context) (BackupFeatures, error) {
	body, err := c.backupPayload(ctx, "/internal/v1/backups", nil)
	if err != nil {
		return BackupFeatures{}, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || (string(fields["enabled"]) != "true" && string(fields["enabled"]) != "false") {
		return BackupFeatures{}, contracts.ErrBackupInvalid
	}
	features := BackupFeatures{Enabled: string(fields["enabled"]) == "true"}
	features.RestoreCopy = features.Enabled && string(fields["restoreCopy"]) == "true"
	features.LocalPoints = features.Enabled && string(fields["localPoints"]) == "true"
	features.StorageCoordination = features.LocalPoints && string(fields["storageCoordination"]) == "true"
	return features, nil
}

// Only small, unambiguous evidence objects cross this boundary. Never
// follow redirects with an authenticated backup request or expose raw errors.
func (c *Client) backupPayload(ctx context.Context, path string, input any) ([]byte, error) {
	method := http.MethodGet
	var payload io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return nil, contracts.ErrBackupInvalid
		}
		method, payload = http.MethodPost, bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	const limit = 16 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return nil, contracts.ErrBackupInvalid
	}
	if resp.StatusCode != http.StatusOK {
		return nil, clientErrorForPayload(path, resp.StatusCode, body)
	}
	if rejectDuplicateJSONFields(body) != nil {
		return nil, contracts.ErrBackupInvalid
	}
	return body, nil
}

// An explicit {"wal":null} means no archive. An unsupported endpoint,
// malformed response or wrong project must not look like a healthy archive.
func (c *Client) WALArchiveStatus(ctx context.Context, projectID, slug string) (*contracts.WALArchiveStatus, error) {
	if !contracts.ValidBackupID(projectID) || !contracts.ValidBackupSlug(slug) {
		return nil, contracts.ErrBackupInvalid
	}
	body, err := c.backupPayload(ctx, "/internal/v1/backups/wal/"+projectID, nil)
	if err != nil {
		return nil, err
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(body, &envelope) != nil || len(envelope) != 1 || envelope["wal"] == nil {
		return nil, contracts.ErrBackupInvalid
	}
	var status *contracts.WALArchiveStatus
	decoder := json.NewDecoder(bytes.NewReader(envelope["wal"]))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&status) != nil || (status != nil && status.Validate(projectID, slug) != nil) {
		return nil, contracts.ErrBackupInvalid
	}
	return status, nil
}

func (c *Client) DatabaseBackup(ctx context.Context, req contracts.DatabaseBackupRequest, recoverOnly bool) (contracts.DatabaseBackup, error) {
	if !req.Valid() {
		return contracts.DatabaseBackup{}, contracts.ErrBackupInvalid
	}
	path := "/internal/v1/backups"
	if recoverOnly {
		path += "/check"
	}
	body, err := c.backupPayload(ctx, path, &req)
	if err != nil {
		return contracts.DatabaseBackup{}, err
	}
	var b contracts.DatabaseBackup
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&b) != nil || b.Validate(req) != nil {
		return contracts.DatabaseBackup{}, contracts.ErrBackupInvalid
	}
	return b, nil
}

func (c *Client) RestoreCopy(ctx context.Context, req contracts.DatabaseBackupRequest) (string, error) {
	body, e := c.backupPayload(ctx, "/internal/v1/backups/restore-copy", &req)
	var out struct{ Copy string }
	if e != nil || json.Unmarshal(body, &out) != nil || !contracts.ValidBackupID(out.Copy) {
		return "", contracts.ErrBackupInvalid
	}
	return out.Copy, nil
}

func (c *Client) MigrateBackupIdentity(ctx context.Context, req contracts.BackupIdentityMigration) error {
	if !req.Valid() {
		return contracts.ErrBackupInvalid
	}
	body, err := c.backupPayload(ctx, "/internal/v1/backups/migrate-identity", &req)
	if err != nil {
		return err
	}
	var ack struct {
		ProjectID string `json:"projectId"`
		Slug      string `json:"slug"`
		Revision  int64  `json:"revision"`
		Verified  bool   `json:"verified"`
	}
	if json.Unmarshal(body, &ack) != nil || !ack.Verified || ack.ProjectID != req.ProjectID || ack.Slug != req.Slug || ack.Revision != req.Revision {
		return contracts.ErrBackupInvalid
	}
	return nil
}
