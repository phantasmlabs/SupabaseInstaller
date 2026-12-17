// One authenticated, non-retrying purchase against the isolated Docker lab.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	sessions, err := os.ReadFile("/work/sessions")
	if err != nil {
		panic(err)
	}
	if len(os.Args) == 4 && os.Args[1] == "duplicate" {
		duplicate(strings.Fields(string(sessions)), os.Args[2:])
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "read" {
		fields := strings.Fields(string(sessions))
		read(fields[0], fields[1])
		return
	}
	if len(os.Args) != 3 {
		panic("expected read or sku and uuid")
	}
	sku, id := os.Args[1], os.Args[2]
	body := fmt.Sprintf(`{"sku":%s,"oid":"%s"}`, sku, id)
	req, err := http.NewRequest("POST", "http://cache0:8081/rest/v1/rpc/sbi_buy", strings.NewReader(body))
	if err != nil {
		panic(err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.Fields(string(sessions))[1])
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	start := time.Now()
	res, err := client.Do(req)
	if err != nil {
		panic(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 || string(b) != `"`+id+`"` {
		panic(fmt.Sprintf("unexpected purchase response %d", res.StatusCode))
	}
	fmt.Println(sku, time.Since(start))
}

func read(sub, token string) {
	c := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for i, path := range []string{"sbi_orders?order=placed_at.desc&limit=10", "sbi_products?category=eq.42&order=id&limit=12&offset=0", "sbi_products?category=eq.43&order=id&limit=12&offset=0"} {
		req, err := http.NewRequest("GET", "http://cache0:8081/rest/v1/"+path, nil)
		if err != nil {
			panic(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-SBI-Read-Consistency", "eventual")
		res, err := c.Do(req)
		if err != nil {
			panic(err)
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		var rows []struct {
			Customer string    `json:"customer"`
			Category int       `json:"category"`
			Placed   time.Time `json:"placed_at"`
		}
		if err != nil || res.StatusCode != 200 || json.Unmarshal(b, &rows) != nil || (i == 0 && len(rows) != 10) || (i != 0 && len(rows) != 12) {
			panic(fmt.Sprintf("read %d HTTP %d rows %d", i, res.StatusCode, len(rows)))
		}
		for j, row := range rows {
			if i == 0 && (row.Customer != sub || row.Placed.IsZero() || (j > 0 && rows[j-1].Placed.Before(row.Placed))) || i != 0 && row.Category != 41+i {
				panic("incorrect shard results")
			}
		}
		fmt.Println(path, len(rows))
	}
}
