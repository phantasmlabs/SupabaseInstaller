package hapreflight

import (
	"context"
	"errors"
	"slices"
	"testing"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type routeFixture struct {
	*writerFixture
	rows  []contracts.HAWriter
	after func()
}

func (f *routeFixture) HAWriters(context.Context) ([]contracts.HAWriter, error) {
	return slices.Clone(f.rows), nil
}
func (f *routeFixture) HAWriter(_ context.Context, id string) (contracts.HAWriter, error) {
	for _, w := range f.rows {
		if w.ID == id {
			return w, nil
		}
	}
	return contracts.HAWriter{}, store.ErrNotFound
}
func (f *routeFixture) ApplyHAWriter(ctx context.Context, q contracts.HAWriterRequest) error {
	w, err := f.HAWriter(ctx, q.ID)
	if err != nil {
		return err
	}
	f.proxy = w
	if err := f.writerFixture.ApplyHAWriter(ctx, q); err != nil {
		return err
	}
	if w.Seat == "B" && f.after != nil {
		f.after()
	}
	return nil
}

func TestWriterRoutesRequireConsistentObservation(t *testing.T) {
	base, s := newWriterFixture()
	a, _, err := s.StartWriter(t.Context(), base.server.ID, "A")
	if err != nil {
		t.Fatal(err)
	}
	b := a
	b.ID, b.Seat, b.NodeID = "second", "B", base.server.Members[1].NodeID
	f := &routeFixture{writerFixture: base, rows: []contracts.HAWriter{b, a}}
	s.Store, s.Agent = f, f
	got, err := s.WriterRoutes(t.Context(), a.PrimaryID)
	if err != nil || got.Seat != "C" || !slices.Equal(got.Hosts, []string{"writer-a", "writer-b"}) || !slices.Equal(got.IDs, []string{a.ID, b.ID}) {
		t.Fatal(got, err)
	}
	for _, mutate := range []func(){
		func() { f.rows = f.rows[:1] },
		func() { f.rows[1].ID = "replaced" },
		func() { f.operation.Leader, f.operation.Target = "B", "B" },
	} {
		f.rows = []contracts.HAWriter{b, a}
		f.after = mutate
		got, err = s.WriterRoutes(t.Context(), a.PrimaryID)
		if !errors.Is(err, ErrWriterChanged) || len(got.Hosts) != 0 {
			t.Fatal("returned stale routes", got, err)
		}
	}
}
