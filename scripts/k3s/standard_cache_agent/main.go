// Anonymous, version-fenced PostgREST read-through cache. Redis is disposable:
// authorization and version evidence always originate from the primary.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Bound all cache allocations independently of HTTP client concurrency.
const maxBody = 128 << 10
const maxRecord = 192 << 10

var unavailable = errors.New("cache unavailable")

// Only the RESP2 subset used by authenticated GET, SET, EVAL and Sentinel.
// Never follow a redirect or use a peer other than one of the two pinned nodes.
func reply(r *bufio.Reader) (string, error) {
	line, err := r.ReadSlice('\n')
	if err != nil || len(line) < 3 || line[len(line)-2] != '\r' {
		return "", unavailable
	}
	s := string(line[1 : len(line)-2])
	switch line[0] {
	case '+', ':':
		return s, nil
	case '$':
		size, err := strconv.Atoi(s)
		if err != nil || size < -1 || size > maxRecord {
			return "", unavailable
		}
		if size == -1 {
			return "", nil
		}
		data := make([]byte, size+2)
		if _, err := io.ReadFull(r, data); err != nil || string(data[size:]) != "\r\n" {
			return "", unavailable
		}
		return string(data[:size]), nil
	}
	return "", unavailable
}

func command(w io.Writer, parts ...string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(parts))
	for _, s := range parts {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(s), s)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func dial(ctx context.Context, addr, password string) (net.Conn, *bufio.Reader, error) {
	c, err := (&net.Dialer{Timeout: 180 * time.Millisecond}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	c.SetDeadline(time.Now().Add(300 * time.Millisecond))
	r := bufio.NewReader(c)
	if command(c, "AUTH", password) == nil {
		if result, e := reply(r); e == nil && result == "OK" {
			return c, r, nil
		}
	}
	c.Close()
	return nil, nil, unavailable
}

type store interface {
	do(context.Context, ...string) (string, error)
}
type sentinel struct {
	servers                            map[string]bool
	voters                             []string
	master, password, sentinelPassword string
	mu                                 sync.Mutex
	addr                               string
	expires                            time.Time
}

func (s *sentinel) discover(ctx context.Context, voter string) string {
	c, r, err := dial(ctx, voter, s.sentinelPassword)
	if err != nil {
		return ""
	}
	defer c.Close()
	if command(c, "SENTINEL", "get-master-addr-by-name", s.master) != nil {
		return ""
	}
	line, err := r.ReadSlice('\n')
	if err != nil || string(line) != "*2\r\n" {
		return ""
	}
	ip, err := reply(r)
	if err != nil {
		return ""
	}
	port, err := reply(r)
	addr := net.JoinHostPort(ip, port)
	if err != nil || !s.servers[addr] {
		return ""
	}
	return addr
}

func (s *sentinel) primary(ctx context.Context) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.expires) {
		return s.addr
	}
	results := make(chan string, len(s.voters))
	for _, v := range s.voters {
		go func() { results <- s.discover(ctx, v) }()
	}
	votes := map[string]int{}
	s.addr = ""
	for range s.voters {
		addr := <-results
		votes[addr]++
		if addr != "" && votes[addr] >= 2 {
			s.addr = addr
			break
		}
	}
	s.expires = time.Now().Add(time.Second)
	return s.addr
}

func (s *sentinel) do(ctx context.Context, args ...string) (string, error) {
	addr := s.primary(ctx)
	if addr == "" {
		return "", unavailable
	}
	c, r, err := dial(ctx, addr, s.password)
	if err != nil {
		return "", err
	}
	defer c.Close()
	if err := command(c, args...); err != nil {
		return "", err
	}
	return reply(r)
}

type cache struct {
	slots              chan struct{}
	table, anon, scope string
	target             *url.URL
	store              store
	transport          http.RoundTripper
	fallback           http.Handler
}

func newCache(target *url.URL, table, anon, scope string, db store) *cache {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.MaxIdleConnsPerHost = 64
	tr.DisableCompression = true
	tr.ResponseHeaderTimeout = 5 * time.Second
	pass := httputil.NewSingleHostReverseProxy(target)
	pass.Transport = tr
	pass.ErrorLog = log.New(io.Discard, "", 0)
	pass.ModifyResponse = func(r *http.Response) error { r.Header.Set("X-SBI-Cache", "BYPASS"); return nil }
	return &cache{make(chan struct{}, 24), table, anon, scope, target, db, tr, pass}
}

func (p *cache) eligible(r *http.Request) bool {
	if r.Method != "GET" || r.URL.RequestURI() != "/"+p.table || r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		return false
	}
	if r.Header.Get("Authorization") != "Bearer "+p.anon || r.Header.Get("Apikey") != p.anon {
		return false
	}
	for key, vals := range r.Header {
		if len(vals) != 1 {
			return false
		}
		switch http.CanonicalHeaderKey(key) {
		case "Apikey", "Authorization", "User-Agent", "Accept-Encoding", "X-Forwarded-For", "X-Forwarded-Proto", "X-Client-Info", "Origin":
		case "Connection":
			if !strings.EqualFold(vals[0], "close") && !strings.EqualFold(vals[0], "keep-alive") {
				return false
			}
		case "Accept":
			if vals[0] != "*/*" && vals[0] != "application/json" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (p *cache) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", p.target.String()+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.anon)
	req.Header.Set("Apikey", p.anon)
	req.Header.Set("Accept", "application/json")
	return p.transport.RoundTrip(req)
}

func (p *cache) version(ctx context.Context) string {
	r, err := p.get(ctx, "/rpc/sbi_cache_version")
	if err != nil {
		return ""
	}
	defer r.Body.Close()
	var v string
	b, err := io.ReadAll(io.LimitReader(r.Body, 257))
	if r.StatusCode != 200 || err != nil || len(b) > 256 || json.Unmarshal(b, &v) != nil || v == "" {
		return ""
	}
	return fmt.Sprintf("sbi:v3:%x", sha256.Sum256([]byte(strings.Join([]string{p.scope, p.table, p.anon, v}, "\x00"))))
}

type item struct {
	Key    string
	Header http.Header
	Body   []byte
}

func (it *item) send(w http.ResponseWriter, mode string) {
	for _, name := range []string{"Content-Type", "Content-Location", "Content-Range", "Content-Profile"} {
		if value := it.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.Header().Set("X-SBI-Cache", mode)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Write(it.Body)
}

const publish = "if redis.call('GET',KEYS[1])==ARGV[1] then redis.call('SET',KEYS[2],ARGV[2],'EX',30);redis.call('DEL',KEYS[1]);return 1 end;return 0"
const unlock = "if redis.call('GET',KEYS[1])==ARGV[1] then return redis.call('DEL',KEYS[1]) end;return 0"

func (p *cache) fill(ctx context.Context, key, token string, w http.ResponseWriter) bool {
	r, err := p.get(ctx, "/"+p.table)
	if err != nil {
		return false
	}
	defer r.Body.Close()
	cc := strings.ToLower(r.Header.Get("Cache-Control"))
	if r.StatusCode != 200 || r.Header.Get("Set-Cookie") != "" || r.Header.Get("Content-Encoding") != "" ||
		strings.Contains(cc, "private") || strings.Contains(cc, "no-store") || strings.Contains(cc, "no-cache") {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(data) > maxBody || !json.Valid(data) {
		return false
	}
	// Never publish or share a response if the version changed during the read.
	if p.version(ctx) != key {
		return false
	}
	it := item{key, r.Header, data}
	raw, err := json.Marshal(it)
	if err == nil && len(raw) <= maxRecord {
		if result, _ := p.store.do(ctx, "EVAL", publish, "2", key+":lock", key, token, string(raw)); result == "1" {
			it.send(w, "MISS")
			return true
		}
	}
	it.send(w, "BYPASS")
	return true
}

func (p *cache) serve(w http.ResponseWriter, r *http.Request) bool {
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-r.Context().Done():
		return false
	case <-time.After(300 * time.Millisecond):
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	key := p.version(ctx)
	if key == "" {
		return false
	}
	until := time.Now().Add(800 * time.Millisecond)
	for attempt := 0; ; attempt++ {
		raw, err := p.store.do(ctx, "GET", key)
		if err != nil {
			return false
		}
		if raw != "" {
			var it item
			if json.Unmarshal([]byte(raw), &it) != nil || it.Key != key || !json.Valid(it.Body) {
				return false
			}
			mode := "HIT"
			if attempt > 0 {
				mode = "COALESCED"
			}
			it.send(w, mode)
			return true
		}
		if attempt == 0 {
			var nonce [16]byte
			rand.Read(nonce[:])
			token := hex.EncodeToString(nonce[:])
			held, err := p.store.do(ctx, "SET", key+":lock", token, "NX", "PX", "4000")
			if err != nil {
				return false
			}
			if held == "OK" {
				// Recheck after winning the lock, another proxy may just have filled it.
				cached, err := p.store.do(ctx, "GET", key)
				if err != nil {
					return false
				}
				if cached == "" && p.fill(ctx, key, token, w) {
					return true
				}
				p.store.do(ctx, "EVAL", unlock, "1", key+":lock", token)
				if cached == "" {
					return false
				}
				continue
			}
		}
		if time.Now().After(until) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (p *cache) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && r.URL.RequestURI() == "/healthz" {
		w.WriteHeader(200)
		return
	}
	if p.eligible(r) && p.serve(w, r) {
		return
	}
	p.fallback.ServeHTTP(w, r)
}

func env(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatal("missing ", k)
	}
	return v
}

func addresses(k string, count int) []string {
	peers := strings.Split(env(k), ",")
	seen := map[string]bool{}
	for _, peer := range peers {
		host, port, err := net.SplitHostPort(peer)
		ip := net.ParseIP(host)
		if err != nil || !ip.IsPrivate() || port == "" || seen[peer] {
			log.Fatal("invalid ", k)
		}
		seen[peer] = true
	}
	if len(seen) != count {
		log.Fatal("unexpected endpoint count ", k)
	}
	return peers
}

func main() {
	debug.SetMemoryLimit(44 << 20)
	s := &sentinel{servers: map[string]bool{}, voters: addresses("SENTINELS", 3), master: env("REDIS_MASTER"), password: env("REDIS_PASSWORD"), sentinelPassword: env("SENTINEL_PASSWORD")}
	for _, addr := range addresses("REDIS_SERVERS", 2) {
		s.servers[addr] = true
	}
	table := env("CACHE_TABLE")
	if !regexp.MustCompile("^[a-z][a-z0-9_]{0,62}$").MatchString(table) {
		log.Fatal("invalid table")
	}
	u := &url.URL{Scheme: "http", Host: addresses("REST_ADDR", 1)[0]}
	p := newCache(u, table, env("ANON_KEY"), env("CACHE_SCOPE"), s)
	bind := os.Getenv("LISTEN_ADDR")
	if bind == "" {
		bind = ":8080"
	}
	log.Fatal((&http.Server{Addr: bind, Handler: p, ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 30 * time.Second}).ListenAndServe())
}
