package haedge

import (
	"context"
	"os"
	"path/filepath"
	"sync"
)

// A configured second controller is mandatory. Treat partial holds as
// isolation in progress, never as a receipt that both listeners drained.
type Group struct{ members []*Session }

func Configured(dir, second, id string) bool {
	if !serverID.MatchString(id) {
		return false
	}
	for _, d := range directories(dir, second) {
		if !filepath.IsAbs(d) {
			return false
		}
		info, err := os.Lstat(filepath.Join(d, id+".sock"))
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			return false
		}
	}
	return true
}

func directories(dir, second string) []string {
	if second == "" {
		return []string{dir}
	}
	return []string{dir, second}
}

func OpenGroup(ctx context.Context, dir, second, server, seats string) (*Group, error) {
	g := &Group{}
	for _, path := range directories(dir, second) {
		s, err := Open(ctx, path, server, seats)
		if err != nil {
			g.Close()
			return nil, invalid
		}
		held := g.Held()
		g.members = append(g.members, s)
		if s.Held() != "" && held != "" && s.Held() != held {
			g.Close()
			return nil, invalid
		}
	}
	return g, nil
}
func (g *Group) Close() {
	for _, s := range g.members {
		s.Close()
	}
}
func (g *Group) Held() string {
	for _, s := range g.members {
		if s.Held() != "" {
			return s.Held()
		}
	}
	return ""
}
func (g *Group) Hold(seat string) error    { return g.change(seat, false) }
func (g *Group) Release(seat string) error { return g.change(seat, true) }
func (g *Group) change(seat string, release bool) error {
	if len(g.members) == 0 || release && g.Held() != seat {
		return invalid
	}
	var wg sync.WaitGroup
	results := make([]error, len(g.members))
	for i, s := range g.members {
		wg.Go(func() {
			if !release {
				results[i] = s.Hold(seat)
			} else if s.Held() != "" {
				results[i] = s.Release(seat)
			}
		})
	}
	wg.Wait()
	for _, err := range results {
		if err != nil {
			return invalid
		}
	}
	return nil
}
