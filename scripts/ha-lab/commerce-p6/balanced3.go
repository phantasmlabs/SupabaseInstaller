// Original P4 balanced commerce client. Run only on an isolated lab network.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	randv2 "math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Hit struct {
	k, us int
	err   string
}

func cpu() [2]int64 {
	b, _ := os.ReadFile("/proc/stat")
	f := strings.Fields(strings.Split(string(b), "\n")[0])
	var a [2]int64
	for i := 1; i <= 8; i++ {
		v, _ := strconv.ParseInt(f[i], 10, 64)
		a[0] += v
		if i == 4 || i == 5 {
			a[1] += v
		}
	}
	return a
}
func seatFor(key string) int {
	var best [32]byte
	result := 0
	for i := 0; i < 3; i++ {
		h := sha256.Sum256([]byte(key + ":" + string(rune('A'+i))))
		if bytes.Compare(h[:], best[:]) > 0 {
			best = h
			result = i
		}
	}
	return result
}

var inflight [3]atomic.Int64

func main() {
	shardUUID := os.Getenv("SHARD_UUID") == "on"
	// Optional diagnostic only. Default comparisons keep all three entry points.
	ownerAffinity := shardUUID && os.Getenv("SHARD_WRITE_AFFINITY") == "on"
	if len(os.Args) < 4 || len(os.Args) > 5 {
		panic("usage: balanced3 concurrency seconds start_epoch [run_name]")
	}
	b, _ := os.ReadFile("sessions")
	users := strings.Fields(string(b))
	if len(users) != 2000 {
		panic("sessions")
	}
	n, _ := strconv.Atoi(os.Args[1])
	d, _ := strconv.Atoi(os.Args[2])
	start, _ := strconv.ParseInt(os.Args[3], 10, 64)
	if n < 1 || d < 1 {
		panic("positive concurrency and seconds required")
	}
	split := os.Getenv("SPLIT") == "1"
	seat := "all"
	if len(os.Args) > 4 {
		seat = os.Args[4]
	}
	c := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: n, MaxIdleConns: n}, Timeout: 6 * time.Second}
	time.Sleep(time.Until(time.Unix(start, 0)))
	a := cpu()
	t := time.Now()
	end := t.Add(time.Duration(d) * time.Second)
	ch := make(chan Hit, 4096)
	var wg sync.WaitGroup
	for ii := 0; ii < n; ii++ {
		i := ii
		base := fmt.Sprintf("http://gw%d:8080/rest/v1/", i%3)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(end) {
				j := randv2.IntN(1000) * 2
				sku := 1 + randv2.IntN(50000)
				v := randv2.IntN(10)
				k := 0
				path := fmt.Sprintf("sbi_products?category=eq.%d&order=id&limit=12&offset=%d", sku%100, randv2.IntN(40)*12)
				method := "GET"
				body := ""
				id := ""
				if v >= 5 && v < 8 {
					k = 1
					path = "sbi_orders?order=placed_at.desc&limit=10"
				} else if v >= 8 {
					k = 2
					path = "rpc/sbi_buy"
					method = "POST"
					var r [16]byte
					rand.Read(r[:])
					if shardUUID {
						r[15] = r[15]&0xfe | byte(sku%2)
					}
					id = fmt.Sprintf("%x-%x-%x-%x-%x", r[:4], r[4:6], r[6:8], r[8:10], r[10:])
					body = fmt.Sprintf(`{"sku":%d,"oid":"%s"}`, sku, id)
				}
				url := base + path
				dest := i % 3
				if os.Getenv("AFFINITY") == "on" {
					if k == 0 {
						dest = seatFor("category:" + strconv.Itoa(sku%100))
					} else if k == 1 {
						dest = seatFor("orders:" + users[j+1])
					}
				}
				if k == 2 && ownerAffinity {
					dest = sku % 2
				}
				if k <= 1 {
					low := 0
					for z := 1; z < 3; z++ {
						if inflight[z].Load() < inflight[low].Load() {
							low = z
						}
					}
					if inflight[dest].Load() > 2*inflight[low].Load()+32 {
						dest = low
					}
				}
				inflight[dest].Add(1)
				url = fmt.Sprintf("http://cache%d:8081/rest/v1/", dest) + path
				if os.Getenv("DIRECT") == "1" {
					host := fmt.Sprintf("rest-%c-1", 'a'+i%3)
					if method == "GET" {
						host = fmt.Sprintf("rest-ro-%c-1", 'b'+i%2)
					}
					url = "http://" + host + ":3000/" + path
				}
				req, _ := http.NewRequest(method, url, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+users[j+1])
				req.Header.Set("Content-Type", "application/json")
				if split && method == "GET" {
					req.Header.Set("X-SBI-Read-Consistency", "eventual")
				}
				begin := time.Now()
				res, e := c.Do(req)
				msg := ""
				if e != nil {
					msg = "transport"
				} else {
					p, e := io.ReadAll(res.Body)
					res.Body.Close()
					if res.StatusCode != 200 {
						msg = fmt.Sprint(res.StatusCode)
						if res.StatusCode == 503 {
							if bytes.Contains(p, []byte("Replica read unavailable")) {
								msg = "503-replica"
							} else if len(p) == 0 {
								msg = "503-empty"
							} else {
								msg = "503-other"
							}
						}

					} else if e != nil || !json.Valid(p) || k == 0 && bytes.Count(p, []byte(`"stock"`)) != 12 || k == 1 && (bytes.Count(p, []byte(users[j])) != 10 || bytes.Count(p, []byte(`"customer"`)) != 10) || k == 2 && !bytes.Contains(p, []byte(id)) {
						msg = "content"
					}
				}
				inflight[dest].Add(-1)
				ch <- Hit{k, int(time.Since(begin).Microseconds()), msg}
				if strings.HasPrefix(msg, "503") {
					time.Sleep(50 * time.Millisecond)
				}
			}
		}()
	}
	go func() { wg.Wait(); close(ch) }()
	var ok [3]int
	errors := map[string]int{}
	failed := 0
	var lat []int
	var types [3][]int
	for h := range ch {
		if h.err != "" {
			errors[fmt.Sprint(h.k, "/", h.err)]++
			failed++
			continue
		}
		ok[h.k]++
		types[h.k] = append(types[h.k], h.us)
		lat = append(lat, h.us)
	}
	sec := time.Since(t).Seconds()
	z := cpu()
	sort.Ints(lat)
	q := func(p int) int {
		if len(lat) == 0 {
			return -1
		}
		return lat[(len(lat)*p-1)/100]
	}
	var byType [3]int
	for i, x := range types {
		sort.Ints(x)
		if len(x) > 0 {
			byType[i] = x[(len(x)*95-1)/100]
		}
	}
	json.NewEncoder(os.Stdout).Encode(map[string]any{"p95_by_type_us": byType, "seat": seat, "split": split, "failed": failed, "success": len(lat), "orders_per_s": float64(ok[2]) / sec, "n": n, "start": start, "sec": sec, "ok": ok, "err": errors, "rps": float64(len(lat)) / sec, "p50us": q(50), "p95us": q(95), "p99us": q(99), "cpu": 100 - 100*float64(z[1]-a[1])/float64(z[0]-a[0])})
}
