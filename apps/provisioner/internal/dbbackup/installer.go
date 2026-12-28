package dbbackup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"

	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

type InstallerRequest struct {
	Status   contracts.ProjectStatus `json:"status"`
	System   string                  `json:"system"`
	ID       string                  `json:"id"`
	Slug     string                  `json:"slug"`
	Revision int64                   `json:"revision"`
	Proof    string                  `json:"proof"`
}

type InstallerBinding struct {
	Assets     string `json:"assets"`
	Template   string `json:"template"`
	ColdSHA256 string `json:"coldSHA256,omitempty"`
	System     string `json:"system"`
	Container  string `json:"container"`
	Image      string `json:"image"`
	Generation string `json:"generation"`
	Inventory  string `json:"inventory"`
}

// The projection is common to an authenticated recovery point and the
// current installation. Storage is verified against the recovered object
// catalog. Operations appended to project.json after capture are not files
// deployed with the runtime, and are separately pinned by Inventory.
func installerAssets(check *pointCheck, index pointIndex) string {
	m := check.meta
	h := sha256.New()
	encoder := json.NewEncoder(h)
	if m.BackupSystemID == "" || m.Rotation != nil || encoder.Encode([]any{m.ProjectID, m.Slug,
		m.BackupSystemID, m.Revision, m.TemplateSHA256, m.Configuration, index.Generation}) != nil {
		return ""
	}
	for _, entry := range index.Files {
		if entry.Path != "project.json" && !strings.HasPrefix(entry.Path, storagePrefix) {
			if encoder.Encode(entry) != nil {
				return ""
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

type Inspector interface {
	ColdInspectionSQL(context.Context, string, string, string, string) (string, error)
	InspectBackupIdentity(context.Context, string, string, string, string, string) error
}

// Pin exactly the current generation, original template, complete user
// function tree and metadata. Don't enumerate the live Storage bucket or
// database files while users write to them.
func installerInventory(ctx context.Context, root *os.Root, req InstallerRequest) (InstallerBinding, contracts.ProjectSecrets, error) {
	var empty InstallerBinding
	var zero contracts.ProjectSecrets
	index, err := managedPaths(root, false)
	if err != nil {
		return empty, zero, ErrVerification
	}
	check := newPointCheck()
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for i := range index.Files {
		f := &index.Files[i]
		if check.scanFile(ctx, root, f, nil) != nil {
			return empty, zero, ErrVerification
		}
		st, e := root.Lstat(f.Path)
		if e != nil || encoder.Encode([]any{f, st.Mode()}) != nil {
			return empty, zero, ErrVerification
		}
	}
	m := check.meta
	if m.ProjectID != req.ID || m.Slug != req.Slug || m.Rotation != nil || m.BackupSystemID == "" || m.BackupSystemID != req.System ||
		m.Revision != req.Revision || m.TemplateSHA256 != hex.EncodeToString(check.template.Sum(nil)) {
		return empty, zero, ErrVerification
	}
	rt := runtimePrefix + index.Generation + "/"
	keys, err := verifiedRuntimeKeys(check.private[rt+".env"], true)
	functions, ok := check.private[rt+".env.functions"]
	if err != nil || !ok || req.Proof == "" ||
		!hmac.Equal([]byte(req.Proof), []byte(contracts.InstallerProof(req.ID, req.Slug, req.Revision, keys, m.Configuration, functions))) {
		return empty, zero, ErrVerification
	}
	return InstallerBinding{Assets: installerAssets(check, index), Template: m.TemplateSHA256, System: m.BackupSystemID, Generation: index.Generation, Inventory: hex.EncodeToString(hash.Sum(nil))}, keys, nil
}

func InspectInstaller(ctx context.Context, fs *projectfs.Root, runner Inspector, req InstallerRequest) (InstallerBinding, error) {
	var empty InstallerBinding
	cold := req.Status == contracts.ProjectStatusStopped
	if (!cold && req.Status != contracts.ProjectStatusRunning) || !contracts.ValidBackupID(req.ID) || !contracts.ValidBackupSlug(req.Slug) || req.Revision < 1 ||
		fs.CheckReconcileProjectPath(req.Slug) != nil {
		return empty, ErrVerification
	}
	dir, err := fs.ProjectPath(req.Slug)
	if err != nil {
		return empty, ErrVerification
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return empty, ErrVerification
	}
	defer root.Close()
	observed, keys, err := installerInventory(ctx, root, req)
	if err != nil {
		return empty, ErrVerification
	}
	id, image, err := databaseContainer(ctx, dir, req.Slug, cold)
	if err != nil {
		return empty, ErrVerification
	}
	var seal string
	if cold {
		seal, err = inspectCold(ctx, runner, req, dir, id, image, keys)
		if err != nil {
			return empty, ErrVerification
		}
	} else {
		nonce := randomSuffix()
		digest := sha256.Sum256([]byte(nonce + ":" + keys.DatabasePassword))
		reply, err := output(ctx, "exec", id, "/bin/sh", "-ec", `pg_isready -q -U supabase_admin -d postgres && printf '%s:%s' "$1" "${POSTGRES_PASSWORD:?}" | sha256sum`, "check", nonce)
		if err != nil || !hmac.Equal([]byte(reply), []byte(hex.EncodeToString(digest[:])+"  -")) ||
			runner.InspectBackupIdentity(ctx, id, req.Slug, req.ID, keys.JWTSecret, observed.System) != nil {
			return empty, ErrVerification
		}
	}
	again, _, e := installerInventory(ctx, root, req)
	current, actual, err := databaseContainer(ctx, dir, req.Slug, cold)
	if e != nil || again != observed || err != nil || current != id || actual != image || ctx.Err() != nil {
		return empty, ErrVerification
	}
	observed.Container, observed.Image, observed.ColdSHA256 = id, image, seal
	return observed, nil
}
