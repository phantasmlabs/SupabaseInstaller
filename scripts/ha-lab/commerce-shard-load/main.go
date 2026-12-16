// Closed-loop client for the private three-writer lab only. No external URL input.
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	random "math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type session struct{ sub, auth string }
type pendingOrder struct {
	base, auth, id string
	sku            int
}

type sample struct {
	pending *pendingOrder
	kind    int
	us      int64
	err     string
}

func uuid(b [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func users(key string) [1000]session {
	var out [1000]session
	enc := base64.RawURLEncoding.EncodeToString
	exp := time.Now().Add(time.Hour).Unix()
	for i := range out {
		// Same identifier as the SQL seed. MD5 does not sign tokens.
		id := uuid(md5.Sum([]byte(fmt.Sprintf("sbi-%d", i))))
		msg := enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc([]byte(fmt.Sprintf(`{"sub":"%s","role":"authenticated","exp":%d}`, id, exp)))
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(msg))
		out[i] = session{id, "Bearer " + msg + "." + enc(mac.Sum(nil))}
	}
	return out
}

func one(c *http.Client, base string, u session) sample {
	k := 0
	sku := 1 + random.IntN(50000)
	method, path, body, id := "GET", fmt.Sprintf("sbi_products?category=eq.%d&order=id&limit=12&offset=%d", sku%100, random.IntN(40)*12), "", ""
	switch v := random.IntN(10); {
	case v >= 8:
		var b [16]byte
		rand.Read(b[:])
		id = uuid(b)
		k, method, path, body = 2, "POST", "rpc/sbi_buy", fmt.Sprintf(`{"sku":%d,"oid":"%s"}`, sku, id)
	case v >= 5:
		k, path = 1, "sbi_orders?order=placed_at.desc&limit=10"
	}
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		log.Fatal(err)
	}
	req.Header.Set("Authorization", u.auth)
	req.Header.Set("Content-Type", "application/json")
	if method == "GET" {
		req.Header.Set("X-SBI-Read-Consistency", "eventual")
	}
	failure := func(reason string) sample {
		row := sample{kind: k, err: reason}
		if k == 2 {
			row.pending = &pendingOrder{base: base, auth: u.auth, id: id, sku: sku}
		}
		return row
	}
	start := time.Now()
	res, err := c.Do(req)
	if err != nil {
		return failure("transport")
	}
	data, err := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return failure(strconv.Itoa(res.StatusCode))
	}
	if err != nil || !json.Valid(data) || k == 0 && bytes.Count(data, []byte(`"stock"`)) != 12 || k == 1 && (bytes.Count(data, []byte(u.sub)) != 10 || bytes.Count(data, []byte(`"customer"`)) != 10) || k == 2 && string(data) != strconv.Quote(id) {
		return failure("content")
	}
	return sample{kind: k, us: time.Since(start).Microseconds()}
}

// Reconcile only after the measured windows. This is a read-only GET for the
// exact buyer, SKU and UUID. Never retry a POST or rewrite the latency samples.
func reconcile(pending []pendingOrder) int {
	client := &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	placed := 0
	for _, p := range pending {
		url := fmt.Sprintf("%srpc/sbi_receipt?sku=%d&oid=%s", p.base, p.sku, p.id)
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			log.Fatal(err)
		}
		req.Header.Set("Authorization", p.auth)
		res, err := client.Do(req)
		if err != nil {
			log.Fatal("receipt unavailable")
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK {
			log.Fatal("receipt lookup failed")
		}
		switch strings.TrimSpace(string(body)) {
		case "true":
			placed++
		case "false":
		default:
			log.Fatal("invalid receipt response")
		}
	}
	return placed
}

func stage(n, seconds int, pool *[1000]session, pending *[]pendingOrder) int {
	tr := &http.Transport{MaxIdleConns: n, MaxIdleConnsPerHost: n}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	records := make(chan sample, 4096)
	var wg sync.WaitGroup
	start := time.Now()
	end := start.Add(time.Duration(seconds) * time.Second)
	for i := range n {
		wg.Go(func() {
			base := fmt.Sprintf("http://api%d:3000/", i%3)
			for time.Now().Before(end) {
				r := one(client, base, pool[random.IntN(len(pool))])
				records <- r
				if r.err == "503" {
					time.Sleep(50 * time.Millisecond)
				}
			}
		})
	}
	go func() { wg.Wait(); close(records) }()
	var ok [3]int
	var latency []int64
	errors := map[string]int{}
	failed := 0
	for s := range records {
		if s.err != "" {
			errors[fmt.Sprintf("%d/%s", s.kind, s.err)]++
			failed++
			if s.pending != nil {
				*pending = append(*pending, *s.pending)
			}
			continue
		}
		ok[s.kind]++
		latency = append(latency, s.us)
	}
	sec := time.Since(start).Seconds()
	sort.Slice(latency, func(i, j int) bool { return latency[i] < latency[j] })
	q := func(p int) int64 {
		if len(latency) == 0 {
			return -1
		}
		return latency[(len(latency)*p-1)/100]
	}
	json.NewEncoder(os.Stdout).Encode(map[string]any{"n": n, "sec": sec, "success": len(latency), "failed": failed, "ok": ok, "err": errors, "rps": float64(len(latency)) / sec, "orders_per_s": float64(ok[2]) / sec, "p50us": q(50), "p95us": q(95), "p99us": q(99)})
	return ok[2]
}

func main() {
	key := os.Getenv("JWT")
	if len(key) != 64 || len(os.Args) != 2 {
		log.Fatal("requires lab JWT and stages")
	}
	pool := users(key)
	buys := 0
	var pending []pendingOrder
	steps := strings.Split(os.Args[1], ",")
	if len(steps) > 16 {
		log.Fatal("too many stages")
	}
	for _, step := range steps {
		a, b, _ := strings.Cut(step, ":")
		n, e := strconv.Atoi(a)
		sec, f := strconv.Atoi(b)
		if e != nil || f != nil || n < 1 || n > 1536 || sec < 1 || sec > 60 {
			log.Fatal("invalid concurrency:seconds")
		}
		buys += stage(n, sec, &pool, &pending)
	}
	placed := reconcile(pending)
	json.NewEncoder(os.Stdout).Encode(map[string]int{"successful_buy_responses": buys, "failed_buy_responses": len(pending), "committed_without_ack": placed, "not_found": len(pending) - placed})
	fmt.Println(buys, placed)
}
