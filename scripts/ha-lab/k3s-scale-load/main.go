// Command k3s-scale-load runs read-only requests against the disposable shop fixture.
// The short-lived anonymous JWT is read from stdin, never from a command argument.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type sample struct {
	role int
	us   int64
	code int
}

func main() {
	rest := flag.String("rest", "", "private REST Service IP")
	fn := flag.String("functions", "", "private Functions Service IP")
	length := flag.Duration("duration", 90*time.Second, "load duration")
	r := flag.Int("readers", 16, "concurrent product requests")
	f := flag.Int("quotes", 4, "concurrent quote requests")
	flag.Parse()
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4097))
	token := strings.TrimSpace(string(raw))
	if err != nil || len(raw) > 4096 || token == "" || !net.ParseIP(*rest).IsPrivate() || !net.ParseIP(*fn).IsPrivate() || *r < 0 || *f < 0 || *r+*f < 1 || *r > 512 || *f > 512 || *length <= 0 || *length > 10*time.Minute {
		fmt.Fprintln(os.Stderr, "invalid lab arguments or token")
		os.Exit(2)
	}
	client := http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: *r + *f}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	start := time.Now()
	ch := make(chan sample, 1024)
	var wg sync.WaitGroup
	for role, n := range []int{*r, *f} {
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := i; time.Since(start) < *length; j++ {
					url := "http://" + net.JoinHostPort(*fn, "9000") + "/quote"
					if role == 0 {
						url = fmt.Sprintf("http://%s/products?select=id,title,price&category=eq.%d&order=id&limit=12&offset=%d", net.JoinHostPort(*rest, "3000"), j%100, (j/100)%40*12)
					}
					req, _ := http.NewRequest("GET", url, nil)
					req.Header.Set("Authorization", "Bearer "+token)
					t := time.Now()
					code := 0
					resp, err := client.Do(req)
					if err == nil {
						code = resp.StatusCode
						b, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
						resp.Body.Close()
						if code == 200 {
							var products []struct{ ID int }
							var quote struct{ Total int }
							if err != nil || (role == 0 && (json.Unmarshal(b, &products) != nil || len(products) != 12 || products[0].ID%100 != j%100)) || (role == 1 && (json.Unmarshal(b, &quote) != nil || quote.Total != 3897)) {
								code = -1
							}
						}
					}
					ch <- sample{role, time.Since(t).Microseconds(), code}
				}
			}()
		}
	}
	go func() { wg.Wait(); close(ch) }()
	var times [2][]int64
	failures := []map[int]int{{}, {}}
	for s := range ch {
		if s.code == 200 {
			times[s.role] = append(times[s.role], s.us)
		} else {
			failures[s.role][s.code]++
		}
	}
	elapsed := time.Since(start).Seconds()
	for i, role := range []string{"rest", "functions"} {
		a := times[i]
		sort.Slice(a, func(x, y int) bool { return a[x] < a[y] })
		var p95 int64
		if len(a) > 0 {
			p95 = a[(len(a)*95-1)/100]
		}
		json.NewEncoder(os.Stdout).Encode(map[string]any{"role": role, "success": len(a), "errors": failures[i], "rps": float64(len(a)) / elapsed, "p95_us": p95, "seconds": elapsed})
	}
}
