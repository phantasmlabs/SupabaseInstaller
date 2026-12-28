package main

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/config"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestInspectStagedLocalProject(t *testing.T) {
	for _, k := range []string{"MANAGER_RELOCATABLE", "MANAGER_VOLUME_ID", "CLUSTER_PROJECT_BINDING_FILE", "K3S_SOCIAL_BINDING_FILE", "MANAGER_PROJECT_ONLY", "HA_SOCIAL_SERVER_ID"} {
		t.Setenv(k, "")
	}
	cfg := config.Config{DatabasePath: filepath.Join(t.TempDir(), "manager.db"), Mode: "standalone", MasterEncryptionKey: bytes.Repeat([]byte{7}, 32)}
	s, err := store.Open(cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.DB().Exec("INSERT INTO admins(id,username,password_hash,must_change_password,created_at,updated_at) VALUES('owner','operator','not-printed',0,'then','then')"); err != nil {
		t.Fatal(err)
	}
	if !sealStage(s.DB(), cfg) {
		t.Fatal("seal")
	}
	keys, err := (secrets.CryptoGenerator{}).Generate()
	if err != nil {
		t.Fatal(err)
	}
	p := contracts.Project{ID: "test-project", Name: "Store", Slug: "store", CreatedAt: time.Now(), UpdatedAt: time.Now(), Health: contracts.HealthHealthy,
		Status: contracts.ProjectStatusRunning, Preset: contracts.PresetLightweight, Deployment: contracts.LocalDeployment()}
	configuration := contracts.ProjectConfiguration{Revision: 1, Services: contracts.Services{Database: true},
		General: contracts.GeneralConfig{Domain: "store.example.com", SiteURL: "https://store.example.com", SupabaseVersion: "self-hosted/v0.8.7"}}
	box, _ := secrets.NewCipher(cfg.MasterEncryptionKey)
	var mutations []store.SecretMutation
	for k, v := range map[string]string{"database-password": keys.DatabasePassword, "jwt-secret": keys.JWTSecret, "service-role-key": keys.ServiceRoleKey, "anon-key": keys.AnonKey} {
		e, err := box.Encrypt(p.ID, k, []byte(v))
		if err != nil {
			t.Fatal(err)
		}
		mutations = append(mutations, store.SecretMutation{Kind: k, Envelope: e})
	}
	if err := s.CreateProjectWithSecrets(t.Context(), p, configuration, mutations); err != nil {
		t.Fatal(err)
	}
	run := func() error {
		var out bytes.Buffer
		if err := inspectUpgrade(cfg, bytes.NewBufferString(base64.StdEncoding.EncodeToString(cfg.MasterEncryptionKey)), &out); err != nil {
			return err
		}
		var report inspection
		if json.Unmarshal(out.Bytes(), &report) != nil || len(report.Projects) != 1 || report.Projects[0].ID != p.ID ||
			len(report.Projects[0].Proof) != 64 || bytes.Contains(out.Bytes(), []byte(keys.DatabasePassword)) || bytes.Contains(out.Bytes(), []byte("not-printed")) {
			t.Fatal("invalid or sensitive inspection output")
		}
		return nil
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	t.Run("preserve", func(t *testing.T) {
		db := s.DB()
		policy := "store:test-project:1:" + strings.Repeat("e", 64)
		t.Setenv("SBI_PRESERVED_STOPPED", policy)
		if _, e := preservedProjects(db, cfg); e == nil {
			t.Fatal("held a running project")
		}
		if err := s.UpdateProjectStatus(t.Context(), p.ID, contracts.ProjectStatusStopped, contracts.HealthStopped); err != nil {
			t.Fatal(err)
		}
		if verifyStage(db, cfg) {
			t.Fatal("added an unapproved hold to an existing seal")
		}
		held, e := preservedProjects(db, cfg)
		if e != nil || !held[p.ID] {
			t.Fatal(e)
		}
		tag, e := stageTag(db, cfg, "owner")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = db.Exec("UPDATE manager_upgrade_identity SET proof=?", tag); e != nil || !verifyStage(db, cfg) {
			t.Fatal("cannot verify approved hold")
		}
		t.Setenv("SBI_PRESERVED_STOPPED", "")
		if verifyStage(db, cfg) {
			t.Fatal("lost hold on restart")
		}
		t.Setenv("SBI_PRESERVED_STOPPED", policy)
		if err := s.UpdateProjectStatus(t.Context(), p.ID, contracts.ProjectStatusRunning, contracts.HealthHealthy); err != nil {
			t.Fatal(err)
		}
		if verifyStage(db, cfg) {
			t.Fatal("started project still accepted as stopped")
		}
		t.Setenv("SBI_PRESERVED_STOPPED", "")
		tag, e = stageTag(db, cfg, "owner")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = db.Exec("UPDATE manager_upgrade_identity SET proof=?", tag); e != nil || !verifyStage(db, cfg) {
			t.Fatal("reset fixture")
		}
	})
	if _, err := s.DB().Exec("UPDATE projects SET config_revision=2"); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil {
		t.Fatal("accepted drift")
	}
	t.Run("preserved ledger cannot issue a runtime proof", func(t *testing.T) {
		db := s.DB()
		if _, err := db.Exec("UPDATE projects SET config_revision=1"); err != nil {
			t.Fatal(err)
		}
		old := p
		old.ID, old.Slug, old.Name = "offline-id", "offline", "Retired"
		old.Status, old.Health = contracts.ProjectStatusStopped, contracts.HealthStopped
		saved := configuration
		saved.General.Domain, saved.General.SiteURL = "old.example.com", "https://old.example.com"
		saved.Services.Storage = true
		var encrypted []store.SecretMutation
		for _, m := range mutations {
			env, e := box.Encrypt(old.ID, m.Kind, []byte(strings.Repeat("v", 40)))
			if e != nil {
				t.Fatal(e)
			}
			encrypted = append(encrypted, store.SecretMutation{Kind: m.Kind, Envelope: env})
		}
		if err := s.CreateProjectWithSecrets(t.Context(), old, saved, encrypted); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE projects SET services_json=json_set(services_json,'$.storage',json('false')) WHERE id='offline-id'`); err != nil {
			t.Fatal(err)
		}
		inspect := func() (inspection, error) {
			var report inspection
			var buf bytes.Buffer
			if err := inspectUpgrade(cfg, bytes.NewBufferString(base64.StdEncoding.EncodeToString(cfg.MasterEncryptionKey)), &buf); err != nil {
				return report, err
			}
			err := json.Unmarshal(buf.Bytes(), &report)
			return report, err
		}
		if _, err := inspect(); err == nil {
			t.Fatal("accepted a service discrepancy without explicit preservation")
		}
		t.Setenv("SBI_PRESERVED_STOPPED", "offline:offline-id:1:"+strings.Repeat("d", 64))
		tag, err := stageTag(db, cfg, "owner")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec("UPDATE manager_upgrade_identity SET proof=?", tag); err != nil {
			t.Fatal(err)
		}
		report, err := inspect()
		if err != nil || len(report.Projects) != 2 {
			t.Fatal("preservation inspection", err)
		}
		for _, row := range report.Projects {
			if row.ID == old.ID && (len(row.PreservedCatalog) != 64 || row.Proof != "") ||
				row.ID == p.ID && (len(row.Proof) != 64 || row.PreservedCatalog != "") {
				t.Fatal("wrong runtime proof scope")
			}
		}
		for _, change := range [][2]string{
			{`UPDATE projects SET services_json=json_set(services_json,'$.storage',json('true')) WHERE id='test-project'`,
				`UPDATE projects SET services_json=json_set(services_json,'$.storage',json('false')) WHERE id='test-project'`},
			{`UPDATE projects SET services_json=json_set(services_json,'$.auth',json('true')) WHERE id='offline-id'`,
				`UPDATE projects SET services_json=json_set(services_json,'$.auth',json('false')) WHERE id='offline-id'`},
			{`UPDATE projects SET status='RUNNING' WHERE id='offline-id'`, `UPDATE projects SET status='STOPPED' WHERE id='offline-id'`},
			{`DELETE FROM project_secrets WHERE project_id='offline-id' AND kind='jwt-secret'`, ""},
		} {
			if _, err = inspect(); err != nil {
				t.Fatal("invalid fixture", err)
			}
			if _, err = db.Exec(change[0]); err != nil {
				t.Fatal(err)
			}
			if _, err = inspect(); err == nil {
				t.Fatal("failed to reject", change[0])
			}
			if change[1] != "" {
				if _, err = db.Exec(change[1]); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}

func TestStageOfflineCatalog(t *testing.T) {
	for _, k := range []string{"MANAGER_RELOCATABLE", "MANAGER_VOLUME_ID", "CLUSTER_PROJECT_BINDING_FILE", "K3S_SOCIAL_BINDING_FILE", "MANAGER_PROJECT_ONLY", "HA_SOCIAL_SERVER_ID"} {
		t.Setenv(k, "")
	}
	root := t.TempDir()
	source := filepath.Join(root, "manager.db")
	cfg := config.Config{DatabasePath: source, Mode: "standalone", MasterEncryptionKey: bytes.Repeat([]byte{53}, 32)}
	key := []byte(base64.StdEncoding.EncodeToString(cfg.MasterEncryptionKey))
	db, err := sql.Open("sqlite", source)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("PRAGMA journal_mode=WAL")
	files, err := filepath.Glob("../../internal/store/migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		n, e := strconv.Atoi(filepath.Base(f)[:3])
		if e != nil {
			t.Fatal(e)
		}
		if n > previousSchema {
			break
		}
		b, e := os.ReadFile(f)
		if e != nil {
			t.Fatal(e)
		}
		exec(string(b))
		exec("INSERT OR IGNORE INTO schema_migrations VALUES(?, 'earlier')", n)
	}
	// Leave the WAL open and uncheckpointed. No application worker is running.
	exec("INSERT INTO admins VALUES('id','operator','test',0,'then','then')")
	exec(`INSERT INTO projects(id,name,slug,domain,site_url,status,health,supabase_version,preset,services_json,created_at,updated_at)
          VALUES('shop','Shop','shop','shop.example.test','https://shop.example.test','STOPPED','UNKNOWN','v0.8.7','compact','{}','then','then');
          INSERT INTO project_configuration VALUES('shop','{"revision":1}','then');
          INSERT INTO project_deployments(project_id,mode,node_id,generation) VALUES('shop','standalone','local',1)`)
	box, _ := secrets.NewCipher(cfg.MasterEncryptionKey)
	env, e := box.Encrypt("shop", "service-role-key", []byte("fixture"))
	if e != nil {
		t.Fatal(e)
	}
	exec("INSERT INTO project_secrets VALUES('shop','service-role-key',?,?,?,'then')", env.Version, env.Nonce, env.Ciphertext)
	t.Run("escrow source is corroboration only", func(t *testing.T) {
		exec("UPDATE projects SET status='RUNNING'")
		for _, kind := range []string{"database-password", "anon-key", "jwt-secret"} {
			env, err := box.Encrypt("shop", kind, []byte("fixture"))
			if err != nil {
				t.Fatal(err)
			}
			exec("INSERT INTO project_secrets VALUES('shop',?,?,?,?, 'then')", kind, env.Version, env.Nonce, env.Ciphertext)
		}
		isolated := filepath.Join(root, "history.db")
		exec("VACUUM INTO ?", isolated)
		copyDB, err := catalog(isolated, "rw")
		if err != nil {
			t.Fatal(err)
		}
		defer copyDB.Close()
		if auditEscrowSource(cfg, isolated) {
			t.Fatal("accepted unmarked copy")
		}
		if _, err = copyDB.Exec("CREATE TABLE region_recovery_isolation(isolated INTEGER PRIMARY KEY); INSERT INTO region_recovery_isolation VALUES(1)"); err != nil {
			t.Fatal(err)
		}
		if !auditEscrowSource(cfg, isolated) || safeCatalog(copyDB, previousSchema) {
			t.Fatal("wrong boundary between escrow check and upgrade")
		}
		bad := cfg
		bad.MasterEncryptionKey = bytes.Repeat([]byte{54}, 32)
		if auditEscrowSource(bad, isolated) {
			t.Fatal("accepted wrong live key")
		}
		exec("UPDATE projects SET status='STOPPED'")
		if auditEscrowSource(cfg, isolated) {
			t.Fatal("accepted changed project")
		}
		exec("DELETE FROM project_secrets WHERE kind!='service-role-key'")
	})
	stage := func(name string) error {
		return stageCatalog(cfg, []string{"stage-upgrade", filepath.Join(root, name)}, bytes.NewReader(key))
	}
	if e := stage("first"); e != nil {
		t.Fatal(e)
	}
	clone := cfg
	clone.DatabasePath = filepath.Join(root, "first", "manager.db")
	if existingCatalog(cfg) || !existingCatalog(clone) {
		t.Fatal("incorrect staged schema")
	}
	clone.MasterEncryptionKey = bytes.Repeat([]byte{54}, 32)
	if existingCatalog(clone) {
		t.Fatal("accepted a different restart key")
	}
	clone.MasterEncryptionKey = cfg.MasterEncryptionKey
	trial, e := catalog(clone.DatabasePath, "rw")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = trial.Exec("UPDATE manager_upgrade_identity SET proof=zeroblob(32)"); e != nil || trial.Close() != nil || existingCatalog(clone) {
		t.Fatal("accepted a changed key binding", e)
	}
	if e := stage("first"); !errors.Is(e, errStaging) {
		t.Fatal("overwrote a stage", e)
	}
	// The sole key in this case is in the original backup. The supplied key
	// and the independent input can match each other and still be wrong.
	for _, test := range []struct{ name, query string }{
		{"corrupt", "UPDATE project_secrets SET ciphertext=zeroblob(32)"},
		{"foreign", "UPDATE project_secrets SET kind='database-password'"},
		{"gap", "DELETE FROM schema_migrations WHERE version=63"},
		{"extra", "INSERT INTO schema_migrations VALUES(10,'unexpected')"},
		{"pending", "INSERT INTO operations(id,type,status,created_at) VALUES('test','UPDATE_CONFIG','ROLLING_BACK','then')"},
		{"isolated", "CREATE TABLE region_recovery_isolation(isolated INTEGER)"},
		{"revision", "UPDATE project_configuration SET config_json='{\"revision\":2}'"},
		{"remote", "UPDATE project_deployments SET node_id='other'"},
		{"lease", "INSERT INTO project_configuration_leases VALUES('shop','owner','then','2099-12-31T00:00:00Z',1)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Use a separate snapshot per conflict. No production is touched.
			cfg.DatabasePath = filepath.Join(root, test.name+".db")
			exec("VACUUM INTO ?", cfg.DatabasePath)
			other, e := catalog(cfg.DatabasePath, "rw")
			if e != nil {
				t.Fatal(e)
			}
			defer other.Close()
			if _, e = other.Exec(test.query); e != nil {
				t.Fatal(e)
			}
			if e = stage(test.name); !errors.Is(e, errCatalog) {
				t.Fatal("conflict was not rejected", e)
			}
			if _, e = os.Stat(filepath.Join(root, test.name)); !os.IsNotExist(e) {
				t.Fatal("published rejected stage")
			}
		})
	}
}
