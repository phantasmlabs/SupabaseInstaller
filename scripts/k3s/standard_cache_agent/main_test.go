package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memory struct {
	sync.Mutex
	data map[string]string
	down bool
}

func (m *memory) do(_ context.Context, args ...string) (string, error) {
	m.Lock()
	defer m.Unlock()
	if m.down {
		return "", unavailable
	}
	switch args[0] {
	case "GET":
		return m.data[args[1]], nil
	case "SET":
		if m.data[args[1]] == "" {
			m.data[args[1]] = args[2]
			return "OK", nil
		}
		return "", nil
	case "EVAL":
		if m.data[args[3]] == args[len(args)-1] && args[1] == unlock {
			delete(m.data, args[3])
			return "1", nil
		}
		if args[1] == publish && m.data[args[3]] == args[5] {
			m.data[args[4]] = args[6]
			delete(m.data, args[3])
			return "1", nil
		}
	}
	return "", unavailable
}

type backend struct {
	version    atomic.Int64
	reads      atomic.Int64
	mismatched atomic.Bool
}

func (b *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/rpc/sbi_cache_version" {
		if b.version.Load() == -1 {
			w.WriteHeader(403)
			return
		}
		fmt.Fprintf(w, "\"generation-%d\"", b.version.Load())
		return
	}
	b.reads.Add(1)
	v := b.version.Load()
	if b.mismatched.Swap(false) {
		b.version.Add(1)
	}
	time.Sleep(50 * time.Millisecond)
	fmt.Fprintf(w, "[%d]", v)
}

func setup(t *testing.T) (*cache, *cache, *memory, *backend) {
	b := new(backend)
	s := httptest.NewServer(b)
	t.Cleanup(s.Close)
	target, _ := url.Parse(s.URL)
	db := &memory{data: map[string]string{}}
	return newCache(target, "products", "anon", "shop", db), newCache(target, "products", "anon", "shop", db), db, b
}

func anon() *http.Request {
	r := httptest.NewRequest("GET", "/products", nil)
	r.Header.Set("apikey", "anon")
	r.Header.Set("Authorization", "Bearer anon")
	return r
}

func perform(p *cache, r *http.Request) (string, string) {
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	return w.Header().Get("X-SBI-Cache"), w.Body.String()
}

func TestConcurrentCrossProxyColdRead(t *testing.T) {
	a, b, _, origin := setup(t)
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mode, body := perform([]*cache{a, b}[i%2], anon())
			if mode == "BYPASS" || body != "[0]" {
				t.Errorf("%s: %s", mode, body)
			}
		}()
	}
	wg.Wait()
	if origin.reads.Load() != 1 {
		t.Fatal(origin.reads.Load())
	}
	origin.version.Add(1)
	if mode, body := perform(b, anon()); mode != "MISS" || body != "[1]" {
		t.Fatal(mode, body)
	}
	if mode, body := perform(a, anon()); mode != "HIT" || body != "[1]" {
		t.Fatal(mode, body)
	}
}
func TestConcurrentCommitAndUnavailableDependencies(t *testing.T) {
	a, _, db, origin := setup(t)
	origin.mismatched.Store(true)
	if mode, body := perform(a, anon()); mode != "BYPASS" || body != "[1]" || len(db.data) != 0 {
		t.Fatal(mode, body)
	}
	if mode, _ := perform(a, anon()); mode != "MISS" {
		t.Fatal(mode)
	}
	origin.version.Store(-1)
	if mode, body := perform(a, anon()); mode != "BYPASS" || body != "[-1]" {
		t.Fatal(mode, body)
	}
	origin.version.Store(2)
	db.down = true
	if mode, body := perform(a, anon()); mode != "BYPASS" || body != "[2]" {
		t.Fatal(mode, body)
	}
}
func TestUserScopeAndRepresentationIsolation(t *testing.T) {
	a, _, _, _ := setup(t)
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer user") },
		func(r *http.Request) { r.Header.Add("apikey", "service") },
		func(r *http.Request) { r.Header.Set("Cookie", "x") },
		func(r *http.Request) { r.Header.Set("Accept-Profile", "other") },
		func(r *http.Request) { r.Header.Set("Range", "0-3") },
		func(r *http.Request) { r.Header.Set("Prefer", "count=exact") },
		func(r *http.Request) { r.Header.Set("Connection", "Authorization") },
		func(r *http.Request) { r.URL.RawQuery = "select=*" },
		func(r *http.Request) { r.URL.Path = "/orders" },
		func(r *http.Request) { r.URL.RawPath = "/%70roducts" },
		func(r *http.Request) { r.Method = "POST" },
	} {
		r := anon()
		mutate(r)
		if a.eligible(r) {
			t.Errorf("unsafe request eligible %v", r)
		}
	}
}
func TestRESPRejectsMalformedData(t *testing.T) {
	for _, s := range []string{"", "-ERR\r\n", "$100000000\r\n", "$1\r\na", "$1\r\na..", "$-2\r\n", "*1\r\n"} {
		if _, err := reply(bufio.NewReader(strings.NewReader(s))); err == nil {
			t.Fatal("invalid reply accepted", s)
		}
	}
}

// Exercise the actual wire protocol. A Sentinel response must never redirect
// the cache credential outside the installer-provided data addresses.
func TestSentinelMajorityAndPinning(t *testing.T) {
	voter := func(ip string) string {
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			c, e := l.Accept()
			if e != nil {
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(time.Second))
			r := bufio.NewReader(c)
			if line, _ := r.ReadString('\n'); line != "*2\r\n" {
				return
			}
			if v, _ := reply(r); v != "AUTH" {
				return
			}
			if v, _ := reply(r); v != "password" {
				return
			}
			fmt.Fprint(c, "+OK\r\n")
			if line, _ := r.ReadString('\n'); line != "*3\r\n" {
				return
			}
			for _, arg := range []string{"SENTINEL", "get-master-addr-by-name", "sbi"} {
				if v, _ := reply(r); v != arg {
					return
				}
			}
			fmt.Fprintf(c, "*2\r\n$%d\r\n%s\r\n$4\r\n6379\r\n", len(ip), ip)
		}()
		return l.Addr().String()
	}
	const a, b, other = "10.0.0.1", "10.0.0.2", "10.0.0.9"
	for _, tc := range []struct{ first, second, third, want string }{
		{a, b, b, b + ":6379"}, {a, b, other, ""}, {other, other, a, ""},
	} {
		s := sentinel{voters: []string{voter(tc.first), voter(tc.second), voter(tc.third)}, servers: map[string]bool{a + ":6379": true, b + ":6379": true}, sentinelPassword: "password", master: "sbi"}
		if got := s.primary(context.Background()); got != tc.want {
			t.Fatalf("got %q want %q", got, tc.want)
		}
	}
}
