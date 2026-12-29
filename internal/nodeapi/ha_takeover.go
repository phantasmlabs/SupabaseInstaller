package nodeapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"reflect"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
)

var errTakeover = errors.New("HA takeover configuration or service unavailable")

// TakeoverService owns the read-only enrollment for the entire Agent lifetime.
// A changed enrollment requires a checked restart, never a live authority swap.
type TakeoverService struct {
	follow  *followEnrollment
	dir     string
	cfg     *TakeoverConfig
	runner  hapgprimary.Runner
	check   hapgprimary.WriterPinCheck
	mu      sync.Mutex
	stopped bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func LoadTakeoverService(dir, root, id string, generation int64) (*TakeoverService, error) {
	cfg, err := LoadTakeoverConfig(dir, id, generation)
	if err != nil {
		return nil, errTakeover
	}
	s := &TakeoverService{dir: dir, cfg: cfg}
	if r := cfg.replacement; r != nil {
		s.runner, err = takeoverRunner(root, r.request)
		if err != nil || os.Getenv("NODE_HA_WRITER_INGRESS") == "1" {
			r.clear()
			return nil, errTakeover
		}
	}
	if cfg.Replica != nil {
		s.runner, s.check, err = takeoverReplicaOwnership(root, cfg.Replica.Request)
		if err != nil {
			clear(cfg.Signer)
			return nil, errTakeover
		}
	}
	if c := cfg.Controller; c != nil {
		c.WithOwnership = s.owned
		c.OnArmed = func() { slog.Info("HA controller armed for pinned lease") }
		var last time.Time
		var previous string
		c.Alert = func(err error) {
			reason := hapgprimary.FailoverReason(err)
			if reason != previous || time.Since(last) >= time.Minute {
				previous = reason
				last = time.Now()
				slog.Warn("HA controller withheld authorization", "reason", reason)
			}
		}
		if c.ValidateEnrollment(cfg.Signer) != nil {
			clear(cfg.Signer)
			return nil, errTakeover
		}
	}
	return s, nil
}

// The controller's directory lock is independent of database lifecycle
// locks. Its RPC can synchronously enter the sampler on the same Agent.
func (s *TakeoverService) owned(ctx context.Context, fn func() error) error {
	if ctx.Err() != nil || s.cfg.Verify() != nil || !s.followValid() {
		return errTakeover
	}
	if err := fn(); err != nil {
		return err
	}
	if ctx.Err() != nil || s.cfg.Verify() != nil || !s.followValid() {
		return errTakeover
	}
	return nil
}

func (s *TakeoverService) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.cancel != nil || !s.followValid() || s.cfg.Verify() != nil || !time.Now().Before(s.cfg.ExpiresAt) {
		return errTakeover
	}
	fd, e := haagentfs.OpenRoot(s.dir)
	if e != nil {
		return errTakeover
	}
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil || s.cfg.Verify() != nil {
		unix.Close(fd)
		return errTakeover
	}
	var listener *net.TCPListener
	if p := s.cfg.Replica; p != nil {
		listener, e = net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(p.TLS.Address))
		if e != nil {
			unix.Close(fd)
			return errTakeover
		}
	}
	ctx, cancel := context.WithDeadline(context.Background(), s.cfg.ExpiresAt)
	s.cancel, s.done = cancel, make(chan struct{})
	go func() {
		defer close(s.done)
		defer unix.Close(fd)
		defer cancel()
		defer clear(s.cfg.Signer)
		defer s.cfg.replacement.clear()
		var wg sync.WaitGroup
		if s.cfg.replacement != nil {
			wg.Go(func() { s.receive(ctx) })
		}
		if listener != nil {
			wg.Go(func() {
				defer listener.Close()
				defer cancel()
				if e := s.sample(ctx, listener); ctx.Err() == nil {
					slog.Error("HA replica service stopped", "reason", e)
				}
			})
		}
		if c := s.cfg.Controller; c != nil {
			wg.Go(func() {
				defer cancel()
				if _, err := c.RunResident(ctx, s.cfg.Signer); ctx.Err() == nil {
					slog.Error("HA controller stopped; reconcile before rearming", "reason", hapgprimary.FailoverReason(err))
				}
			})
		}
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-ticker.C:
				if s.cfg.Verify() != nil || !s.followValid() {
					slog.Error("HA takeover enrollment changed; stopping takeover services")
					cancel()
				}
			}
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			slog.Error("HA takeover enrollment expired")
		}
		wg.Wait()
	}()
	return nil
}

func (s *TakeoverService) sample(ctx context.Context, l *net.TCPListener) error {
	p := s.cfg.Replica
	own := func(ctx context.Context, fn func() error) error {
		return s.owned(ctx, func() error { return s.check(ctx, fn) })
	}
	var last time.Time
	for ctx.Err() == nil {
		var pin hapgprimary.ReplicaPin
		sample, stop := context.WithTimeout(ctx, 10*time.Second)
		err := own(sample, func() error {
			var e error
			if receipt := s.runner.Replacement; receipt != nil {
				if f := s.follow; f != nil {
					pin, e = s.runner.PinFollowingTarget(sample, p.Request, s.cfg.DCS.Previous, *receipt, s.cfg.DCS, f.cfg.GrantHistory, f.cfg.GrantKey)
					return e
				}
				pin, e = s.runner.PinTarget(sample, p.Request, s.cfg.DCS.Previous, *receipt, s.cfg.DCS)
			} else {
				pin, e = s.runner.PinReplica(sample, p.Request, s.cfg.DCS.Previous)
			}
			return e
		})
		stop()
		if err == nil {
			slog.Info("HA replica sampler pinned", "seat", p.Request.DCS.Workspace.Seat)
			return p.Serve(ctx, l, pin, s.cfg.DCS, own)
		}
		if time.Since(last) >= time.Minute && ctx.Err() == nil {
			slog.Warn("HA sampler waiting for authenticated streaming replica")
			last = time.Now()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return ctx.Err()
}

func (s *TakeoverService) Close() {
	s.mu.Lock()
	s.stopped = true
	done := s.done
	if s.cancel != nil {
		s.cancel()
	} else {
		s.cfg.replacement.clear()
		clear(s.cfg.Signer)
	}
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

// CheckLocal detects conflicting listeners and mismatched local writer
// enrollments before the installer stops the previous Agent.
func (s *TakeoverService) CheckLocal(address, writerDir, root string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil || s.stopped {
		return errTakeover
	}
	s.follow = nil
	p := s.cfg.Replica
	if p == nil {
		return nil
	}
	agent, e := netip.ParseAddrPort(address)
	if e != nil || p.TLS.Address == agent || p.Export != nil && p.Export.TLS.Address == agent {
		return errTakeover
	}
	if writerDir == "" {
		if s.needsFollow() {
			return errTakeover
		}
		return nil
	}
	w := p.Request.DCS.Workspace
	raw, e := readWriterConfig(writerDir)
	defer clear(raw)
	if e != nil {
		return errTakeover
	}
	pin, e := (writerSource{writerDir, root, w.NodeID, w.Generation}).parse(raw)
	if e != nil || pin.occupied(agent) || p.Export != nil && pin.occupied(p.Export.TLS.Address) || pin.occupied(p.TLS.Address) || pin.receiver == nil || pin.cfg.Previous != s.cfg.DCS.Previous {
		return errTakeover
	}
	q := pin.cfg.Switch
	if q.PrimaryID != p.Request.PrimaryID || q.SeedID != p.Request.SeedID || q.StandbyID != p.Request.StandbyID || !reflect.DeepEqual(q.DCS, p.Request.DCS) {
		return errTakeover
	}
	if c := s.cfg.Controller; c != nil {
		if !controllerMatchesWriter(c, w.Seat, pin) {
			return errTakeover
		}
	}
	if s.needsFollow() {
		if root != s.runner.Root || s.runner.Replacement.ValidateFollowing(p.Request, s.cfg.DCS.Previous, pin.cfg.GrantHistory, pin.cfg.GrantKey) != nil {
			return errTakeover
		}
		s.follow = &followEnrollment{writerDir, pin.hash, pin.cfg}
	}
	return nil
}

func controllerMatchesWriter(c *hapgprimary.DistributedTakeover, seat string, pin *writerPin) bool {
	for _, r := range c.Writers {
		if r.Seat != seat {
			continue
		}
		target := pin.receiver.TLS
		if !pin.cfg.GrantKey.Equal(r.Key) || target.Address != r.TLS.Address || target.PeerSHA256 != sha256.Sum256(r.TLS.Identity.Certificate[0]) || r.TLS.PeerSHA256 != sha256.Sum256(target.Identity.Certificate[0]) || target.Identity.Leaf.VerifyHostname(r.TLS.ServerName) != nil {
			return false
		}
		return true
	}
	return false
}

type followEnrollment struct {
	dir  string
	hash [sha256.Size]byte
	cfg  WriterIngressConfig
}

func (s *TakeoverService) needsFollow() bool {
	return s.runner.Replacement != nil && s.runner.Replacement.Standby.Leader != s.cfg.DCS.Previous
}

func (s *TakeoverService) followValid() bool {
	if !s.needsFollow() {
		return true
	}
	f := s.follow
	if f == nil {
		return false
	}
	raw, err := readWriterConfig(f.dir)
	defer clear(raw)
	return err == nil && sha256.Sum256(raw) == f.hash
}
