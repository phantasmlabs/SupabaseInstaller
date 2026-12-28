package dbbackup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"supabase-manager/apps/provisioner/internal/dbidentity"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

func TestInstallerColdStream(t *testing.T) {
	archive := func(tamper string, reverse bool) (string, error) {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		names := []string{"config", "config/pgsodium_root.key", "data", "data/global", "data/global/pg_control", "data/PG_VERSION"}
		if reverse {
			names[0], names[1], names[2], names[3], names[4], names[5] = names[2], names[3], names[4], names[5], names[0], names[1]
		}
		if tamper != "" {
			names = append(names, tamper)
		}
		for _, name := range names {
			h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0600}
			if name == "config" || name == "data" || name == "data/global" {
				h.Typeflag = tar.TypeDir
				h.Mode = 0700
			}
			if name == "data/link" {
				h.Typeflag = tar.TypeSymlink
				h.Linkname = "/etc"
			}
			if e := w.WriteHeader(h); e != nil {
				t.Fatal(e)
			}
		}
		if w.Close() != nil {
			t.Fatal("tar")
		}
		return coldArchive(&buf, io.Discard, "secret", "assertion")
	}
	seal, err := archive("", false)
	other, e := archive("", true)
	if e != nil || err != nil || seal != other || len(seal) != 64 {
		t.Fatal("unstable evidence")
	}
	for _, name := range []string{"data/link", "data/postmaster.pid", "data/../key", "data/PG_VERSION", "data/recovery.signal", "script"} {
		if _, e := archive(name, false); e == nil {
			t.Fatal("accepted", name)
		}
	}
}

// An already registered database must retain its binding even if an older
// point has valid credentials. Only this test engine substitutes SQL output.
type enrolledEngine struct{ *pointTestEngine }

func (e enrolledEngine) verifyCatalog(ctx context.Context, b contracts.DatabaseBackup, r io.Reader, c *pointCatalog) error {
	id := c.identity
	if id == nil || !id.requireBinding {
		return ErrVerification
	}
	binding := dbidentity.Binding(e.jwt, b.ProjectID, b.Slug, b.SystemID)
	s := sha256.Sum256([]byte(id.nonce + ":" + binding))
	if !id.match("-|" + hex.EncodeToString(s[:])) {
		return ErrVerification
	}
	c.identity = nil
	defer func() { c.identity = id }()
	return e.pointTestEngine.verifyCatalog(ctx, b, r, c)
}

func TestInstallerPointMatchesFunctionsAndConfiguration(t *testing.T) {
	f := newPointFixture(t)
	f.repo.engine = enrolledEngine{f.engine}
	data, err := os.ReadFile(filepath.Join(f.dir, "project.json"))
	var m projectfs.Metadata
	if err != nil || json.Unmarshal(data, &m) != nil {
		t.Fatal(err)
	}
	m.BackupSystemID = "8652944"
	raw, _ := json.Marshal(m)
	fixtureWrite(t, filepath.Join(f.dir, "project.json"), string(raw))
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	assets := func() string {
		root, err := os.OpenRoot(f.dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		idx, err := managedPaths(root, false)
		if err != nil {
			t.Fatal(err)
		}
		c := newPointCheck()
		for i := range idx.Files {
			if err := c.scanFile(t.Context(), root, &idx.Files[i], nil); err != nil {
				t.Fatal(err)
			}
		}
		return installerAssets(c, idx)
	}
	if _, proof, e := f.repo.VerifyInstallerPoint(t.Context(), b.BackupID, assets()); e != nil || !proof.DatabaseJWTMatched {
		t.Fatal("valid point rejected", e)
	}
	fixtureWrite(t, filepath.Join(f.dir, functionPrefix, "main/index.ts"), "changed")
	if _, _, e := f.repo.VerifyInstallerPoint(t.Context(), b.BackupID, assets()); e == nil {
		t.Fatal("point with outdated function accepted")
	}
}
