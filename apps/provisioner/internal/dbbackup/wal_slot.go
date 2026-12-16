package dbbackup

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"regexp"
	"time"

	"supabase-manager/internal/contracts"
)

var (
	ErrSlotLimit   = errors.New("WAL protection requires a positive finite max_slot_wal_keep_size")
	ErrSlotBehind  = errors.New("catch up completed WAL before enabling retention")
	ErrSlotLost    = errors.New("WAL slot missing, invalidated or beyond the archive boundary")
	ErrSlotUnsafe  = errors.New("cannot verify ownership or state of the WAL slot")
	ErrSlotPending = errors.New("incomplete WAL slot creation; inspect the private binding and source before releasing it")
	slotName       = regexp.MustCompile("^sbi_wal_[a-f0-9]{32}$")
)

// Only the private, authenticated live binding knows the random slot name.
// Neither an offline backup nor a Manager request can select a source slot.
type walSlot struct {
	Name        string                  `json:"name"`
	Pending     bool                    `json:"pending,omitempty"`
	CheckedAt   time.Time               `json:"checkedAt"`
	Observation *contracts.WALRetention `json:"observation,omitempty"`
}

func (s *walSlot) valid() bool {
	return slotName.MatchString(s.Name) && (s.Observation == nil || !s.Pending && !s.CheckedAt.IsZero() && s.Observation.Validate() == nil)
}

func (a walBinding) observation(at time.Time) *contracts.WALRetention {
	if a.Slot == nil {
		return nil
	}
	// A crash between the head commit and slot confirmation must never
	// attach the previous healthy observation to the new head.
	if a.Slot.Pending || a.Slot.Observation == nil || !a.Slot.CheckedAt.Equal(at) {
		return &contracts.WALRetention{State: "unavailable"}
	}
	return a.Slot.Observation
}

type slotSnapshot struct {
	LimitMiB   int64
	Exists     bool
	Physical   bool
	Active     bool
	Temporary  bool
	WALStatus  string
	RestartLSN string
	SafeBytes  *int64
}

type slotSource interface {
	walSource
	readSlot(context.Context, string, contracts.DatabaseBackup, string) (slotSnapshot, error)
	reserveSlot(context.Context, string, contracts.DatabaseBackup, string) error
	advanceSlot(context.Context, string, contracts.DatabaseBackup, string, string) error
	dropSlot(context.Context, string, contracts.DatabaseBackup, string) error
}

func (s slotSnapshot) usable() bool {
	return s.Exists && s.Physical && !s.Temporary && !s.Active
}

func (s slotSnapshot) bounded() bool {
	return s.LimitMiB > 0 && s.LimitMiB <= math.MaxInt32
}

func (r *Repository) saveBinding(a *walBinding) error {
	return r.writeRecord(filepath.Join(r.root, walPrefix+a.ProjectID), walActive, *a)
}

func (r *Repository) createSlot(ctx context.Context, token string, b contracts.DatabaseBackup, a *walBinding) error {
	src, ok := r.engine.(slotSource)
	if !ok {
		return ErrSource
	}
	slot := &walSlot{Name: "sbi_wal_" + randomSuffix(), Pending: true}
	info, err := src.readSlot(ctx, token, b, slot.Name)
	if err != nil {
		return err
	}
	if info.Exists {
		return ErrSlotUnsafe
	}
	if !info.bounded() {
		return ErrSlotLimit
	}

	// Record intent first. A crash or a lost reply leaves an identifiable
	// pending name, never an automatically adopted or forgotten source slot.
	a.Slot = slot
	if err = r.saveBinding(a); err != nil {
		return err
	}
	if err = src.reserveSlot(ctx, token, b, slot.Name); err != nil {
		return errors.Join(ErrSlotPending, err)
	}
	slot.Pending = false
	return r.saveBinding(a)
}

func (r *Repository) releaseSlot(ctx context.Context, root string, b contracts.DatabaseBackup, a *walBinding) error {
	src, ok := r.engine.(slotSource)
	if !ok {
		return ErrSource
	}
	token, _, err := src.inspectWAL(ctx, root, b, false)
	if err != nil {
		return err
	}
	slot := a.Slot
	info, err := src.readSlot(ctx, token, b, slot.Name)
	if err != nil {
		return err
	}
	if info.Exists {
		if slot.Pending {
			return ErrSlotPending
		}
		if !info.usable() {
			return ErrSlotUnsafe
		}
		// Invalidate the healthy observation before a destructive operation.
		slot.Observation = nil
		if err = r.saveBinding(a); err != nil {
			return err
		}
		if err = src.dropSlot(ctx, token, b, slot.Name); err != nil {
			return err
		}
	}
	a.Slot = nil
	return r.saveBinding(a)
}

func (r *Repository) confirmSlot(ctx context.Context, token string, b contracts.DatabaseBackup, a *walBinding, head walChain) error {
	src, ok := r.engine.(slotSource)
	if !ok {
		return ErrSource
	}
	slot := a.Slot
	if slot.Pending {
		return ErrSlotPending
	}
	obs, err := observeSlot(ctx, src, token, b, slot.Name, head)
	if err != nil && !errors.Is(err, ErrSlotLost) {
		return err
	}
	slot.Observation = &obs
	slot.CheckedAt = head.CheckedAt
	if saveErr := r.saveBinding(a); saveErr != nil {
		return saveErr
	}
	return err
}

func observeSlot(ctx context.Context, src slotSource, token string, b contracts.DatabaseBackup, name string, head walChain) (contracts.WALRetention, error) {
	var empty contracts.WALRetention
	boundary := (firstSegment(b) + head.Segments) * segmentSize
	for attempt := 0; attempt < 2; attempt++ {
		s, err := src.readSlot(ctx, token, b, name)
		if err != nil {
			return empty, err
		}
		if !s.Exists || s.WALStatus == "lost" {
			return contracts.WALRetention{State: "lost"}, ErrSlotLost
		}
		if !s.usable() {
			return empty, ErrSlotUnsafe
		}
		restart, err := lsnValue(s.RestartLSN)
		if err != nil || restart == 0 {
			return empty, ErrSlotUnsafe
		}
		// Immediately reserved slots can start inside the in-progress
		// segment. Advancing beyond that file would skip unarchived WAL.
		if restart/segmentSize > boundary/segmentSize {
			return contracts.WALRetention{State: "lost"}, ErrSlotLost
		}
		if s.WALStatus != "reserved" && s.WALStatus != "extended" && s.WALStatus != "unreserved" {
			return empty, ErrSlotUnsafe
		}
		// A DBA can remove the limit after activation. Continue confirming
		// durable data to avoid pinning WAL indefinitely on a healthy source,
		// but never report finite protection until the cap is restored.
		if restart < boundary && head.State != "gap" && head.State != "unavailable" {
			if attempt != 0 {
				return empty, ErrSlotUnsafe
			}
			if err = src.advanceSlot(ctx, token, b, name, formatLSN(boundary)); err != nil {
				return empty, err
			}
			continue
		}
		if !s.bounded() {
			return empty, ErrSlotLimit
		}
		if s.SafeBytes == nil {
			return empty, ErrSlotUnsafe
		}
		safe := max(*s.SafeBytes, 0)
		limit := s.LimitMiB << 20
		state := "reserved"
		if s.WALStatus == "unreserved" || safe <= max(limit/5, segmentSize) {
			state = "at_risk"
		}
		obs := contracts.WALRetention{State: state, LimitBytes: limit, SafeBytes: &safe, RestartLSN: formatLSN(restart)}
		return obs, obs.Validate()
	}
	return empty, ErrSlotUnsafe
}
