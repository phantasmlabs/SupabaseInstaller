package dbbackup

import (
	"errors"
	"os"
	"testing"
)

func TestLiveObjectStatus(t *testing.T) {
	f := newPointFixture(t)
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	check := func(c *pointCatalog) error { return c.match(fixtureRow()) }
	status, err := checkLiveObjects(t.Context(), f.dir, b, check)
	if err != nil || status.Objects != 1 || status.ObjectBytes != int64(len(fixtureBody)) || status.BackupID != b.BackupID {
		t.Fatal(status, err)
	}
	if _, err := checkLiveObjects(t.Context(), f.dir, b, func(*pointCatalog) error { return nil }); !errors.Is(err, ErrPointCatalog) {
		t.Fatal("orphan accepted", err)
	}
	if _, err := checkLiveObjects(t.Context(), f.dir, b, func(c *pointCatalog) error {
		if err := check(c); err != nil {
			return err
		}
		return os.WriteFile(f.object, []byte("other content"), 0600)
	}); !errors.Is(err, ErrPointChanged) {
		t.Fatal("concurrent write accepted", err)
	}
	if _, err := checkLiveObjects(t.Context(), f.dir, b, check); !errors.Is(err, ErrPointCatalog) {
		t.Fatal("changed bytes accepted", err)
	}
}
