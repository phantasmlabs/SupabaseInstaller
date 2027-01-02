package store

import (
	"bytes"
	"path/filepath"
	"strconv"
	"testing"

	"supabase-manager/apps/manager/internal/secrets"
)

// Exercise historical schemas rather than clearing the version of a new database.
func TestSocialUpgradeKeepsCredentials(t *testing.T) {
	for _, version := range []int{57, 60, 61, 62, 63} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "manager.db")
			legacy := seedPreDeploymentStore(t, path)
			files, err := migrationFiles.ReadDir("migrations")
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				n, err := strconv.Atoi(f.Name()[:3])
				if err != nil {
					t.Fatal(err)
				}
				if n <= 16 || n > version {
					continue
				}
				script, err := migrationFiles.ReadFile("migrations/" + f.Name())
				if err != nil {
					t.Fatal(err)
				}
				if _, err = legacy.Exec(string(script)); err != nil {
					t.Fatal(f.Name(), err)
				}
				if _, err = legacy.Exec("INSERT OR IGNORE INTO schema_migrations VALUES(?, '2026-12-01T00:00:00Z')", n); err != nil {
					t.Fatal(err)
				}
			}
			box, err := secrets.NewCipher(bytes.Repeat([]byte{8}, 32))
			if err != nil {
				t.Fatal(err)
			}
			var serverID string
			oldStore := &Store{db: legacy}
			if version >= 60 {
				serverID = legacySocialServer(t, oldStore)
			}
			channels := []string{"wechat", "weibo", "alipay", "taobao"}
			for _, channel := range channels {
				kind := "social:" + channel
				if serverID != "" {
					haEnvelope, err := box.Encrypt("ha."+serverID, kind, []byte("ha-"+channel))
					if err != nil {
						t.Fatal(err)
					}
					if _, err = legacy.Exec("INSERT INTO ha_social_login(server_id,provider,envelope_version,nonce,ciphertext) VALUES(?,?,?,?,?)", serverID, kind, haEnvelope.Version, haEnvelope.Nonce, haEnvelope.Ciphertext); err != nil {
						t.Fatal(err)
					}
				}
				envelope, e := box.Encrypt("p", kind, []byte("fixture-"+channel))
				if e != nil {
					t.Fatal(e)
				}
				if _, e = legacy.Exec("INSERT INTO social_login VALUES(?,?,?,?,?)", "p", kind, envelope.Version, envelope.Nonce, envelope.Ciphertext); e != nil {
					t.Fatal(e)
				}
			}
			wantEvents := 0
			if version >= 62 {
				wantEvents = 1
				if _, err = legacy.Exec("INSERT INTO social_events(scope,provider,stage,result,elapsed_ms) VALUES('p','wechat','/callback','ok',10)"); err != nil {
					t.Fatal(err)
				}
			}
			if err = legacy.Close(); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				current, e := Open(path)
				if e != nil {
					t.Fatal(e)
				}
				for _, channel := range channels {
					kind := "social:" + channel
					if serverID != "" {
						var stored secrets.Envelope
						err := current.DB().QueryRow("SELECT envelope_version,nonce,ciphertext FROM ha_social_login WHERE server_id=? AND provider=?", serverID, kind).Scan(&stored.Version, &stored.Nonce, &stored.Ciphertext)
						if err != nil {
							t.Fatal(err)
						}
						cleartext, err := box.Decrypt("ha."+serverID, kind, stored)
						if err != nil || string(cleartext) != "ha-"+channel {
							t.Fatal("HA credential changed", channel)
						}
					}
					env, e := current.SocialLogin(t.Context(), "p", kind)
					if e != nil {
						t.Fatal(e)
					}
					raw, e := box.Decrypt("p", kind, env)
					if e != nil || string(raw) != "fixture-"+channel {
						t.Fatal("credential changed", channel)
					}
				}
				var count int
				if e = current.DB().QueryRow("SELECT count(*) FROM social_events").Scan(&count); e != nil || count != wantEvents {
					t.Fatal("event mismatch", count, e)
				}
				var def string
				if e = current.DB().QueryRow("SELECT dflt_value FROM pragma_table_info('ha_auth_origins') WHERE name='manual_linking'").Scan(&def); e != nil || def != "0" {
					t.Fatal("unsafe default", def, e)
				}
				if e = current.Close(); e != nil {
					t.Fatal(e)
				}
			}
		})
	}
}
