package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Run against quiescent fixture data. Every entrance receives the same UUID
// for a given SKU. Only a matching PostgREST receipt counts as success.
func duplicate(fields []string, ids []string) {
	client := &http.Client{Timeout: 7 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	call := func(seat int, token, body string) []byte {
		method, path := "GET", "sbi_orders?order=placed_at.desc&limit=10"
		if body != "" {
			method, path = "POST", "rpc/sbi_buy"
		}
		req, err := http.NewRequest(method, fmt.Sprintf("http://cache%d:8081/rest/v1/%s", seat, path), strings.NewReader(body))
		if err != nil {
			panic(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if method == "GET" {
			req.Header.Set("X-SBI-Read-Consistency", "eventual")
		}
		res, err := client.Do(req)
		if err != nil {
			panic(err)
		}
		defer res.Body.Close()
		out, err := io.ReadAll(io.LimitReader(res.Body, 8193))
		if err != nil || res.StatusCode != 200 || len(out) > 8192 {
			panic(fmt.Sprintf("seat %d, %s HTTP %d", seat, method, res.StatusCode))
		}
		return out
	}
	check := func(seat, user int) bool {
		var rows []struct{ ID, Customer string }
		if json.Unmarshal(call(seat, fields[user+1], ""), &rows) != nil || len(rows) != 10 {
			panic("invalid order projection")
		}
		counts := [2]int{}
		for _, row := range rows {
			if row.Customer != fields[user] {
				panic("wrong subject")
			}
			for j, id := range ids {
				if row.ID == id {
					counts[j]++
				}
			}
		}
		if user != 0 {
			if counts != [2]int{} {
				panic("other subject sees order")
			}
			return true
		}
		return counts == [2]int{1, 1}
	}
	for seat := range 3 {
		check(seat, 0)
		check(seat, 0)
	}
	start := time.Now()
	var wg sync.WaitGroup
	for seat := range 3 {
		for j, id := range ids {
			wg.Go(func() {
				body := fmt.Sprintf(`{"sku":%d,"oid":"%s"}`, 42+j, id)
				if string(call(seat, fields[1], body)) != `"`+id+`"` {
					panic("missing receipt")
				}
			})
		}
	}
	wg.Wait()
	for seat := range 3 {
		for !check(seat, 0) {
			if time.Since(start) > 4*time.Second {
				panic("projection not refreshed")
			}
			time.Sleep(10 * time.Millisecond)
		}
		check(seat, 2)
	}
	fmt.Println("6 receipts, both orders visible once on all seats, distinct subject isolated", time.Since(start))
}
