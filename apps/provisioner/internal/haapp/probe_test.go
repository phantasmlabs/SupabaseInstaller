package haapp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProbeRejectsUntrustedScope(t *testing.T) {
	project := "sbi-replicas-" + strings.Repeat("e", 32)
	for _, tc := range []struct {
		p    string
		r, f int
	}{{"other", 1, 1}, {project + "/x", 1, 1}, {project, 0, 1}, {project, 101, 1}, {project, 1, -1}, {project, 1, 101}} {
		if probeUntil(t.Context(), tc.p, tc.r, tc.f, func(context.Context, ...string) ([]byte, error) { t.Fatal("unexpected Docker call"); return nil, nil }, 0) == nil {
			t.Fatal(tc)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(Probe(ctx, project, 1, 1), context.Canceled) {
		t.Fatal("ignored cancellation")
	}
}

func TestProbeChecksEveryReplica(t *testing.T) {
	project := "sbi-replicas-" + strings.Repeat("e", 32)
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	for _, name := range []string{"ok", "retry", "replacement", "missing", "extra", "stopped", "malformed", "duplicate", "unavailable", "httpFail"} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			calls := map[string]int{}
			listings := 0
			run := func(ctx context.Context, args ...string) ([]byte, error) {
				mu.Lock()
				defer mu.Unlock()
				if args[0] == "container" {
					if !slices.Contains(args, "label=com.docker.compose.project="+project) || !slices.Contains(args, "--all") || !slices.Contains(args, "--no-trunc") {
						t.Fatal(args)
					}
					if slices.Contains(args, "label=com.docker.compose.service=functions") {
						if name == "duplicate" {
							return []byte(a + " running"), nil
						}
						return []byte(c + " running"), nil
					}
					if !slices.Contains(args, "label=com.docker.compose.service=rest") {
						t.Fatal(args)
					}
					listings++
					switch name {
					case "missing":
						return []byte(a + " running"), nil
					case "extra":
						return []byte(a + " running\n" + b + " running\n" + c + " running"), nil
					case "stopped":
						return []byte(a + " exited\n" + b + " running"), nil
					case "malformed":
						return []byte("abc running\n" + b + " running"), nil
					case "unavailable":
						return nil, errors.New("private diagnostic")
					case "replacement":
						if listings == 2 {
							return []byte(strings.Repeat("d", 64) + " running\n" + a + " running"), nil
						}
					}
					if listings%2 == 0 {
						return []byte(b + " running\n" + a + " running"), nil
					}
					return []byte(a + " running\n" + b + " running"), nil
				}
				n := slices.Index(args, "--network")
				if args[0] != "run" || n < 0 || !slices.Contains(args, "--pull=never") || !slices.Contains(args, "--rm") {
					t.Error(args)
					return nil, errors.New("unexpected invocation")
				}
				id := strings.TrimPrefix(args[n+1], "container:")
				calls[id]++
				url := "http://127.0.0.1:3000/"
				if id == c {
					url = "http://127.0.0.1:9000/health"
				}
				if args[len(args)-1] != url {
					t.Error(args)
				}
				if id == c && (name == "httpFail" || name == "retry" && calls[id] == 1) {
					return nil, errors.New("private diagnostic")
				}
				return nil, nil
			}
			var err error
			if name == "retry" {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				err = probeUntil(ctx, project, 2, 1, run, time.Millisecond)
			} else {
				err = probeOnce(t.Context(), project, 2, 1, run)
			}
			if name == "ok" || name == "retry" {
				expected := 1
				if name == "retry" {
					expected = 2
				}
				if err != nil || calls[a] != expected || calls[b] != expected || calls[c] != expected {
					t.Fatal(err, calls)
				}
			} else if err == nil || strings.Contains(err.Error(), "private diagnostic") {
				t.Fatal(err)
			}
		})
	}
}
