package hatruststore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// PostgresSeat binds a locally owned runtime to its staged, immutable trust pair.
// The caller serializes cluster maintenance and supplies seats in A/B/C order.
type PostgresSeat struct {
	Root    string
	Pair    contracts.HATrustRotationRequest
	Runtime PostgresRuntime
}

// PostgresRotation reports the last verified prefix of the nine reloads.
// On ErrPostgresUnconfirmed the current state must be inspected again.
type PostgresRotation struct {
	Initial, Verified int
	Restored          bool
}

func pgPhase(step, seat int) ReloadPhase {
	return [...]ReloadPhase{CurrentOnly, CurrentOverlap, NextOverlap, NextOnly}[(step+2-seat)/3]
}

// RotatePostgres resumes a partially completed rotation or explicitly unwinds
// it. Only a valid prefix of the ordered changes is accepted. Every new leaf
// requires all three dual roots; retiring a root requires all three new leaves.
// No private material leaves the local store. Existing sessions are unchanged.
func RotatePostgres(ctx context.Context, seats [3]PostgresSeat, target ReloadPhase) (PostgresRotation, error) {
	unknown := PostgresRotation{Initial: -1, Verified: -1}
	if target != CurrentOnly && target != NextOnly {
		return unknown, errUnavailable
	}
	first := seats[0].Pair
	var ca [32]byte
	for i, s := range seats {
		a, b := s.Pair.Current, s.Pair.Next
		if s.Pair.Action != "check" || !s.Pair.ValidAt(time.Now()) || a.Seat != string(rune('A'+i)) ||
			a.ID != first.Current.ID || b.ID != first.Next.ID || a.ServerID != first.Current.ServerID ||
			a.ManifestSHA256 != first.Current.ManifestSHA256 || !a.ExpiresAt.Equal(first.Current.ExpiresAt) ||
			!b.ExpiresAt.Equal(first.Next.ExpiresAt) || s.Runtime.Signal == nil ||
			!s.Runtime.Endpoint.Addr().IsLoopback() || s.Runtime.Endpoint.Port() == 0 {
			return unknown, errUnavailable
		}
		for _, prior := range seats[:i] {
			if a.NodeID == prior.Pair.Current.NodeID || s.Runtime.Endpoint == prior.Runtime.Endpoint || s.Runtime.Dir == prior.Runtime.Dir {
				return unknown, errUnavailable
			}
		}
		roots, err := CheckRotation(ctx, s.Root, a, b, s.Pair.Digest)
		if err != nil || len(roots["pg-ca.crt"]) == 0 {
			return unknown, errUnavailable
		}
		digest := sha256.Sum256(roots["pg-ca.crt"])
		if i > 0 && ca != digest {
			return unknown, errUnavailable
		}
		ca = digest
	}
	var phases [3]ReloadPhase
	for i, s := range seats {
		for _, phase := range []ReloadPhase{CurrentOnly, CurrentOverlap, NextOverlap, NextOnly} {
			if s.matches(ctx, phase) {
				phases[i] = phase
				break
			}
		}
		if phases[i] == "" {
			return unknown, ErrPostgresUnconfirmed
		}
	}
	for step := 0; step <= 9; step++ {
		if phases == [3]ReloadPhase{pgPhase(step, 0), pgPhase(step, 1), pgPhase(step, 2)} {
			goal := 9
			if target == CurrentOnly {
				goal = 0
			}
			return walkPostgres(ctx, step, goal, func(ctx context.Context, i int, from, to ReloadPhase) error {
				s := seats[i]
				return ReloadPostgres(ctx, s.Root, s.Pair, from, to, s.Runtime)
			}, func(ctx context.Context, step int) bool {
				for i, s := range seats {
					if !s.matches(ctx, pgPhase(step, i)) {
						return false
					}
				}
				return ctx.Err() == nil
			})
		}
	}
	return unknown, ErrPostgresUnconfirmed
}

func (s PostgresSeat) matches(ctx context.Context, phase ReloadPhase) bool {
	return WithReloadFiles(ctx, s.Root, s.Pair, phase, func(files map[string][]byte) error {
		base, err := haagentfs.OpenRoot(s.Runtime.Dir)
		if err != nil {
			return errUnavailable
		}
		defer unix.Close(base)
		dir, err := haagentfs.PrivateDir(base, "tls", false)
		if err != nil {
			return errUnavailable
		}
		defer unix.Close(dir)
		if haagentfs.Lock(ctx, dir) != nil {
			return errUnavailable
		}
		for _, name := range contracts.HAPostgresTrustFiles {
			v, err := haagentfs.ReadFile(dir, name, 64<<10)
			ok := err == nil && len(v) > 0 && bytes.Equal(v, files[name])
			clear(v)
			if !ok {
				return errUnavailable
			}
		}
		if !s.Runtime.probe(ctx, "pg-"+strings.ToLower(s.Pair.Current.Seat), files) || !haagentfs.SameDir(base, dir, "tls") {
			return errUnavailable
		}
		return nil
	}) == nil
}

func walkPostgres(ctx context.Context, start, goal int, move func(context.Context, int, ReloadPhase, ReloadPhase) error, verify func(context.Context, int) bool) (PostgresRotation, error) {
	report := PostgresRotation{Initial: start, Verified: start}
	step := start
	advance := func(ctx context.Context, dest int) error {
		next := step + 1
		if dest < step {
			next = step - 1
		}
		i := min(step, next) % 3
		if err := move(ctx, i, pgPhase(step, i), pgPhase(next, i)); err != nil {
			return err
		}
		step = next
		if !verify(ctx, step) {
			return errUnavailable
		}
		report.Verified = step
		return nil
	}
	for step != goal {
		err := ctx.Err()
		if err == nil {
			err = advance(ctx, goal)
		}
		if err == nil {
			continue
		}
		if errors.Is(err, ErrPostgresUnconfirmed) {
			return report, ErrPostgresUnconfirmed
		}
		// Re-prove the exact starting point for compensation, even on cancellation.
		restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		defer cancel()
		if !verify(restore, step) {
			return report, ErrPostgresUnconfirmed
		}
		for step != start {
			if restore.Err() != nil || advance(restore, start) != nil {
				return report, ErrPostgresUnconfirmed
			}
		}
		report.Verified = start
		report.Restored = true
		return report, err
	}
	return report, nil
}
