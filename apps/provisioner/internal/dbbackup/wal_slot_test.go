package dbbackup

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

type retentionSource struct {
	*walFixture
	snap                     slotSnapshot
	name                     string
	creates, advances, drops int
	createErr, advanceErr    error
	onAdvance                func(string)
	afterStream              func()
	payload                  io.Reader
}

func (s *retentionSource) streamWAL(ctx context.Context, token string, names []string, consume func(io.Reader) error) error {
	err := s.walFixture.streamWAL(ctx, token, names, func(r io.Reader) error {
		if s.payload != nil {
			return consume(io.MultiReader(io.LimitReader(r, walHeaderSize), s.payload))
		}
		return consume(r)
	})
	if err == nil && s.afterStream != nil {
		s.afterStream()
	}
	return err
}

func (s *retentionSource) readSlot(_ context.Context, token string, _ contracts.DatabaseBackup, name string) (slotSnapshot, error) {
	if token != "fixed" || !slotName.MatchString(name) || s.name != "" && s.name != name {
		return slotSnapshot{}, ErrSlotUnsafe
	}
	return s.snap, nil
}
func (s *retentionSource) reserveSlot(_ context.Context, _ string, _ contracts.DatabaseBackup, name string) error {
	if s.snap.Exists {
		return ErrSlotUnsafe
	}
	s.creates++
	s.name = name
	s.snap.Exists = true
	return s.createErr
}
func (s *retentionSource) advanceSlot(_ context.Context, _ string, _ contracts.DatabaseBackup, name, target string) error {
	if name != s.name {
		return ErrSlotUnsafe
	}
	if s.onAdvance != nil {
		s.onAdvance(target)
	}
	s.advances++
	if s.advanceErr == nil {
		s.snap.RestartLSN = target
	}
	return s.advanceErr
}
func (s *retentionSource) dropSlot(_ context.Context, _ string, _ contracts.DatabaseBackup, name string) error {
	if name != s.name {
		return ErrSlotUnsafe
	}
	s.drops++
	s.snap.Exists = false
	s.name = ""
	return nil
}

func retentionRepository(t *testing.T) (*Repository, *retentionSource, contracts.DatabaseBackup) {
	t.Helper()
	r, w, b := walRepository(t)
	safe := int64(513 << 20)
	s := &retentionSource{walFixture: w, snap: slotSnapshot{Physical: true, LimitMiB: 512, RestartLSN: "0/3000028", WALStatus: "reserved", SafeBytes: &safe}}
	r.engine = s
	if st, err := r.ArchiveWAL(t.Context(), "", b.BackupID, "enable"); err != nil || st.Retention != nil || s.creates != 0 {
		t.Fatal("expected collection without a slot")
	}
	return r, s, b
}

func TestWALRetentionDurableConfirmation(t *testing.T) {
	r, s, b := retentionRepository(t)
	run := func(action string) (*contracts.WALArchiveStatus, error) {
		return r.ArchiveWAL(t.Context(), "", b.BackupID, action)
	}
	for range 2 {
		st, err := run("protect")
		if err != nil || st.Retention == nil || st.Retention.State != "reserved" || s.creates != 1 || s.advances != 0 {
			t.Fatalf("protect %+v %v", st, err)
		}
		raw, _ := json.Marshal(st)
		if strings.Contains(string(raw), s.name) {
			t.Fatal("slot name leaked")
		}
	}
	s.closed = 4
	s.onAdvance = func(target string) {
		c, err := r.readChain(b)
		if err != nil || c.EndLSN != target || c.Segments != 1 || c.Retention != nil || r.walkWAL(t.Context(), b, c, nil) != nil {
			t.Fatal("advanced before durable WAL publication")
		}
		st, err := run("status")
		if err != nil || st.Retention.State != "unavailable" {
			t.Fatal("reported a healthy slot before confirmation")
		}
	}
	s.advanceErr = ErrSource
	if st, err := run("sync"); !errors.Is(err, ErrSource) || st.Retention.State != "unavailable" || s.reads != 1 {
		t.Fatal("confirmation error hidden")
	}
	s.advanceErr = nil
	r.pollWAL(t.Context(), "")
	st, err := run("status")
	if err != nil || st.Retention.State != "reserved" || st.Retention.RestartLSN != "0/4000000" || s.reads != 1 || s.advances != 2 {
		t.Fatal("did not retry only failed confirmation")
	}
	for _, safe := range []int64{0, -1, 102 << 20} {
		s.snap.SafeBytes = &safe
		if st, err = run("sync"); err != nil || st.Retention.State != "at_risk" || *st.Retention.SafeBytes != max(safe, 0) {
			t.Fatalf("missed low budget: %d", safe)
		}
	}
	if st, err = run("unprotect"); err != nil || st.Retention != nil || s.drops != 1 || st.Segments != 1 {
		t.Fatal("unprotect removed archive or retained slot")
	}
	if _, err = run("disable"); err != nil || s.drops != 1 {
		t.Fatal("duplicate release")
	}
}

func TestWALRetentionRejectsUnsafeSlot(t *testing.T) {
	for _, tc := range []string{"unlimited", "zero", "collision", "lost", "missing", "foreign", "temporary", "active", "ahead", "pending", "changed-limit", "different-db"} {
		t.Run(tc, func(t *testing.T) {
			r, s, b := retentionRepository(t)
			run := func(action string) (*contracts.WALArchiveStatus, error) {
				return r.ArchiveWAL(t.Context(), "", b.BackupID, action)
			}
			switch tc {
			case "unlimited":
				s.snap.LimitMiB = -1
			case "zero":
				s.snap.LimitMiB = 0
			case "collision":
				s.snap.Exists = true
			case "pending":
				s.createErr = ErrSource
			}
			_, err := run("protect")
			if tc == "unlimited" || tc == "zero" || tc == "collision" {
				if err == nil || s.creates != 0 {
					t.Fatal("accepted unsafe slot creation")
				}
				if st, err := run("status"); err != nil || st.Retention != nil {
					t.Fatal("persisted unowned slot")
				}
				return
			}
			if tc == "pending" {
				if !errors.Is(err, ErrSlotPending) {
					t.Fatal("failed to record incomplete registration")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "foreign":
				s.snap.Physical = false
			case "temporary":
				s.snap.Temporary = true
			case "active":
				s.snap.Active = true
			case "lost":
				s.snap.WALStatus = "lost"
			case "missing":
				s.snap.Exists = false
			case "ahead":
				s.snap.RestartLSN = "0/4000000"
			case "changed-limit":
				s.snap.LimitMiB = -1
			case "different-db":
				s.fail = ErrSource
			}
			st, err := run("sync")
			if err == nil || s.advances != 0 || s.creates != 1 {
				t.Fatal("unexpected slot mutation")
			}
			if tc == "lost" || tc == "missing" || tc == "ahead" {
				if st.Retention.State != "lost" || !errors.Is(err, ErrSlotLost) {
					t.Fatal("missing loss alert")
				}
				if _, err := run("protect"); !errors.Is(err, ErrSlotLost) || s.creates != 1 {
					t.Fatal("silently replaced lost slot")
				}
			} else if st.Retention.State != "unavailable" {
				t.Fatal("reported unsafe slot as healthy")
			}
			switch tc {
			case "pending", "foreign", "temporary", "active", "different-db":
				if _, err = run("disable"); err == nil || s.drops != 0 {
					t.Fatal("released unverified slot")
				}
				if st, err = run("status"); err != nil || st.Retention == nil {
					t.Fatal("lost binding after failed release")
				}
			case "missing":
				if _, err = run("disable"); err != nil || s.drops != 0 {
					t.Fatal("could not detach missing slot")
				}
			}
		})
	}
}

func TestWALRetentionRejectsTamperedOwnership(t *testing.T) {
	r, s, b := retentionRepository(t)
	if _, err := r.ArchiveWAL(t.Context(), "", b.BackupID, "protect"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.root, walPrefix+b.ProjectID, walActive)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(string(raw), s.name, "sbi_wal_"+randomSuffix(), 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = r.ArchiveWAL(t.Context(), "", b.BackupID, "disable"); err == nil || s.drops != 0 {
		t.Fatal("released a tampered slot")
	}
}

func TestWALRetentionVerifiesBaseBeforeReserving(t *testing.T) {
	r, s, b := retentionRepository(t)
	if err := os.Remove(filepath.Join(r.root, b.BackupID, artifact)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ArchiveWAL(t.Context(), "", b.BackupID, "protect"); !errors.Is(err, ErrVerification) || s.creates != 0 {
		t.Fatal("a missing base reserved a source slot")
	}
}

func TestWALRetentionLimitRemovedAfterCreation(t *testing.T) {
	r, s, b := retentionRepository(t)
	if _, err := r.ArchiveWAL(t.Context(), "", b.BackupID, "protect"); err != nil {
		t.Fatal(err)
	}
	s.snap.LimitMiB = -1
	s.snap.SafeBytes = nil
	s.closed = 4
	st, err := r.ArchiveWAL(t.Context(), "", b.BackupID, "sync")
	if !errors.Is(err, ErrSlotLimit) || st.Retention.State != "unavailable" || s.advances != 1 || s.snap.RestartLSN != st.EndLSN {
		t.Fatalf("unsafe limit change: %+v %v", st, err)
	}
	if _, err := r.ArchiveWAL(t.Context(), "", b.BackupID, "unprotect"); err != nil || s.drops != 1 {
		t.Fatal("cannot release unbounded slot")
	}
}
