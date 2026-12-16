package ports

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type boundProbe struct {
	node  string
	check func(int) (bool, error)
}

func (p boundProbe) NodeID() string { return p.node }
func (p boundProbe) AvailableContext(_ context.Context, port int) (bool, error) {
	if p.check != nil {
		return p.check(port)
	}
	return true, nil
}

type unexpectedLocalProbe struct{ t *testing.T }

func (p unexpectedLocalProbe) Available(int) bool {
	p.t.Fatal("local probe used for a non-local project")
	return false
}

func createBoundProject(t *testing.T, s *store.Store, id, node string) {
	t.Helper()
	createPortProject(t, s, id)
	if _, err := s.DB().Exec(`UPDATE project_deployments SET node_id=? WHERE project_id=?`, node, id); err != nil {
		t.Fatal(err)
	}
}

func TestAllocatorRequiresBoundProbeAndUnchangedTarget(t *testing.T) {
	s := openPortStore(t)
	ctx := t.Context()
	createBoundProject(t, s, "one", "node-a")
	bad := boundProbe{node: "node-b", check: func(int) (bool, error) {
		t.Fatal("wrong node was probed")
		return false, nil
	}}
	createPortProject(t, s, "here")
	wrongHost := NewAllocatorWithContextProbe(s, 8100, 8101, fakeProbe{}, bad)
	if _, err := wrongHost.ReserveMany(ctx, "here", []Kind{KindAPI}); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("remote probe used as local Docker probe: %v", err)
	}
	for _, allocator := range []*Allocator{
		NewAllocator(s, 8100, 8101, unexpectedLocalProbe{t}),
		NewAllocatorWithContextProbe(s, 8100, 8101, unexpectedLocalProbe{t}, fakeContextProbe{}),
		NewNodeAllocator(s, 8100, 8101, "node-a", bad),
		NewNodeAllocator(s, 8100, 8101, "node-b", bad),
		NewNodeAllocator(s, 8100, 8101, "node-a", nil),
	} {
		for _, fn := range []func(context.Context, string, []Kind) (map[Kind]int, error){allocator.ReserveMany, allocator.CandidateMany} {
			if _, err := fn(ctx, "one", []Kind{KindAPI}); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
				t.Fatalf("mismatched probe: %v", err)
			}
		}
		if err := allocator.ReleaseProject(ctx, "one"); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
			t.Fatalf("mismatched release: %v", err)
		}
	}
	failure := errors.New("probe unavailable")
	offline := NewNodeAllocator(s, 8100, 8101, "node-a", boundProbe{node: "node-a", check: func(int) (bool, error) {
		return false, failure
	}})
	if _, err := offline.ReserveMany(ctx, "one", []Kind{KindAPI}); !errors.Is(err, failure) {
		t.Fatalf("unavailable probe: %v", err)
	}
	moved := NewNodeAllocator(s, 8100, 8101, "node-a", boundProbe{node: "node-a", check: func(int) (bool, error) {
		_, err := s.DB().Exec(`UPDATE project_deployments SET generation=generation+1 WHERE project_id='one'`)
		return true, err
	}})
	for _, fn := range []func(context.Context, string, []Kind) (map[Kind]int, error){moved.ReserveMany, moved.CandidateMany} {
		if _, err := fn(ctx, "one", []Kind{KindAPI}); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
			t.Fatalf("stale probe: %v", err)
		}
	}
	if _, err := s.ReservedPort(ctx, "one", "API"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("probe failure leaked an allocation: %v", err)
	}
}

func TestNodeAllocatorsSeparateClaimsCandidatesAndReleases(t *testing.T) {
	s := openPortStore(t)
	ctx := t.Context()
	createBoundProject(t, s, "one", "node-a")
	createBoundProject(t, s, "two", "node-b")
	createBoundProject(t, s, "three", "node-a")
	createPortProject(t, s, "local")
	nodeA := NewNodeAllocator(s, 8100, 8102, "node-a", boundProbe{node: "node-a"})
	nodeB := NewNodeAllocator(s, 8100, 8102, "node-b", boundProbe{node: "node-b"})
	for id, a := range map[string]*Allocator{"one": nodeA, "two": nodeB, "local": NewAllocator(s, 8100, 8102, fakeProbe{})} {
		got, err := a.ReserveMany(ctx, id, []Kind{KindAPI, KindAPI})
		if err != nil || got[KindAPI] != 8100 {
			t.Fatalf("reserve %s = %v, %v", id, got, err)
		}
	}
	cfg := contracts.ProjectConfiguration{General: contracts.GeneralConfig{Domain: "one.example.com"}, Services: contracts.Services{Studio: true}}
	cfg.Network.APIPort, cfg.Network.StudioPort = 8100, 8101
	op := contracts.Operation{ID: "op", ProjectID: "one", Type: contracts.OperationUpdateConfig, Status: contracts.OperationQueued, CreatedAt: time.Now()}
	d, err := s.GetProjectDeployment(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AdmitConfiguration(ctx, store.ConfigurationAdmission{ProjectID: "one", Owner: op.ID, Operation: op, Configuration: cfg, ExpectedDeployment: d, ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	for id, a := range map[string]*Allocator{"three": nodeA, "two": nodeB} {
		for _, fn := range []func(context.Context, string, []Kind) (map[Kind]int, error){a.CandidateMany, a.ReserveMany} {
			got, err := fn(ctx, id, []Kind{KindStudio})
			if want := map[string]int{"three": 8102, "two": 8101}[id]; err != nil || got[KindStudio] != want {
				t.Fatalf("select %s = %v, %v, want %d", id, got, err, want)
			}
		}
	}
	if err := nodeB.Release(ctx, "two", KindStudio); err != nil {
		t.Fatal(err)
	}
	if err := nodeB.ReleaseProject(ctx, "two"); err != nil {
		t.Fatal(err)
	}
	for _, port := range []int{8100, 8101} {
		if used, err := s.PortInUseOnNode(ctx, "node-a", port); err != nil || !used {
			t.Fatalf("freed node-a port %d: %v, %v", port, used, err)
		}
		if used, err := s.PortInUseOnNode(ctx, "node-b", port); err != nil || used {
			t.Fatalf("retained node-b port %d: %v, %v", port, used, err)
		}
	}
}

func TestConcurrentInstallAndCandidateCannotBothClaimSameNodePort(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "manager.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	createPortProject(t, s, "install")
	createPortProject(t, s, "update")
	a := NewAllocator(s, 8100, 8101, fakeProbe{})
	cfg := contracts.ProjectConfiguration{General: contracts.GeneralConfig{Domain: "update.example.com"}}
	cfg.Network.APIPort = 8101
	op := contracts.Operation{ID: "op", ProjectID: "update", Type: contracts.OperationUpdateConfig, Status: contracts.OperationQueued, CreatedAt: time.Now()}
	var installErr, updateErr error
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		_, installErr = a.ReserveMany(ctx, "install", []Kind{KindAPI, KindStudio})
	})
	wg.Go(func() {
		<-start
		_, _, updateErr = other.AdmitConfiguration(ctx, store.ConfigurationAdmission{ProjectID: "update", Owner: op.ID, Operation: op, Configuration: cfg, ExpectedRevision: 1})
	})
	close(start)
	wg.Wait()
	if !(installErr == nil && errors.Is(updateErr, store.ErrConfigurationConflict) || errors.Is(installErr, ErrExhausted) && updateErr == nil) {
		t.Fatalf("install = %v, update = %v, want exactly one winner", installErr, updateErr)
	}
	if used, err := s.PortInUse(ctx, 8100); err != nil || used != (installErr == nil) {
		t.Fatalf("partial reservation: %v, %v", used, err)
	}
}

func TestConcurrentInstallsOnOneNodeUseDistinctPorts(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "manager.db")
	first, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	createBoundProject(t, first, "one", "node-a")
	createBoundProject(t, second, "two", "node-a")
	// Both probes observe a free first port before either writer commits.
	ready, resume := make(chan struct{}, 2), make(chan struct{})
	probe := boundProbe{node: "node-a", check: func(port int) (bool, error) {
		if port == 8100 {
			ready <- struct{}{}
			<-resume
		}
		return true, nil
	}}
	type result struct {
		ports map[Kind]int
		err   error
	}
	results := make(chan result, 2)
	for id, s := range map[string]*store.Store{"one": first, "two": second} {
		go func() {
			allocator := NewNodeAllocator(s, 8100, 8101, "node-a", probe)
			ports, err := allocator.ReserveMany(ctx, id, []Kind{KindAPI})
			results <- result{ports, err}
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case result := <-results:
			close(resume)
			t.Fatalf("reservation finished before both probes: %+v", result)
		case <-time.After(5 * time.Second):
			close(resume)
			t.Fatal("timed out waiting for concurrent probes")
		}
	}
	close(resume)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.ports[KindAPI] == b.ports[KindAPI] {
		t.Fatalf("concurrent allocations = %+v and %+v", a, b)
	}
}
