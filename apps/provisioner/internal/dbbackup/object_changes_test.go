package dbbackup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"supabase-manager/internal/contracts"
)

type comparisonEngine struct {
	*testEngine
	rows map[string][]storageRow
}

func (e *comparisonEngine) verifyCatalog(ctx context.Context, b contracts.DatabaseBackup, src io.Reader, c *pointCatalog) error {
	verifier := pointTestEngine{testEngine: e.testEngine, rows: e.rows[b.BackupID]}
	return verifier.verifyCatalog(ctx, b, src, c)
}

func TestCompareObjects(t *testing.T) {
	f := newPointFixture(t)
	engine := &comparisonEngine{testEngine: f.engine.testEngine, rows: map[string][]storageRow{}}
	f.repo.engine = engine
	capture := func(id string, rows ...storageRow) {
		t.Helper()
		f.req.BackupID = id
		engine.rows[id] = rows
		if _, err := f.capture(t); err != nil {
			t.Fatal(err)
		}
	}
	old := fixtureRow()
	capture("before", old)
	capture("same", old)
	current := old
	current.Version = "22222222-2222-4333-8444-555555555555"
	next := filepath.Join(filepath.Dir(f.object), current.Version)
	if err := os.Rename(f.object, next); err != nil {
		t.Fatal(err)
	}
	capture("after", current)
	if err := os.Remove(next); err != nil {
		t.Fatal(err)
	}
	capture("empty")
	for _, want := range []ObjectChanges{
		{FromID: "before", ToID: "same", Unchanged: 1},
		{FromID: "before", ToID: "after", Changed: 1},
		{FromID: "after", ToID: "empty", Deleted: 1},
		{FromID: "empty", ToID: "before", Added: 1},
	} {
		got, err := f.repo.CompareObjects(t.Context(), want.FromID, want.ToID)
		if err != nil || got != want {
			t.Fatalf("got %+v, %v want %+v", got, err, want)
		}
	}
	reject := func(id string) {
		t.Helper()
		got, err := f.repo.CompareObjects(t.Context(), "before", id)
		if err == nil || got != (ObjectChanges{}) {
			t.Fatal(id, got, err)
		}
	}
	reject("../same")
	reject("before")
	engine.rows["after"] = []storageRow{old}
	reject("after")
	if err := os.Truncate(filepath.Join(f.repo.root, "same", pointArtifact), 1); err != nil {
		t.Fatal(err)
	}
	reject("same")
}
func TestObjectIndexRejectsAmbiguousRows(t *testing.T) {
	index := objectIndex{}
	row := fixtureRow()
	f := pointFile{SHA256: "hash", Attributes: map[string]string{"content-type": "text/plain"}}
	if err := index.add(row, f); err != nil {
		t.Fatal(err)
	}
	row.Version = ""
	if !errors.Is(index.add(row, f), ErrPointCatalog) {
		t.Fatal("accepted two versions of one logical key")
	}
	row = fixtureRow()
	for _, next := range []pointFile{{SHA256: "changed", Attributes: f.Attributes}, {SHA256: f.SHA256, Attributes: map[string]string{"content-type": "text/html"}}} {
		alt := objectIndex{}
		if err := alt.add(row, next); err != nil {
			t.Fatal(err)
		}
		for key, hash := range index {
			if alt[key] == hash {
				t.Fatal("missed object mutation")
			}
		}
	}
}
