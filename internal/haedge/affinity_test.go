package haedge

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAffinityMinimalRemapping(t *testing.T) {
	if AffinitySeat("ABCD", "category:1") != "" || AffinitySeat("AB", "") != "" {
		t.Fatal("invalid input")
	}
	counts := map[string]int{}
	for i := 0; i < 2000; i++ {
		key := "category:" + strconv.Itoa(i)
		seat := AffinitySeat("ABC", key)
		counts[seat]++
		for _, pair := range []string{"AB", "AC", "BC"} {
			mapped := AffinitySeat(pair, key)
			if !strings.Contains(pair, mapped) || mapped == "" || strings.Contains(pair, seat) && seat != mapped {
				t.Fatalf("%v %v -> %v on %v", i, seat, mapped, pair)
			}
		}
	}
	for _, s := range []string{"A", "B", "C"} {
		if counts[s] < 500 || counts[s] > 850 {
			t.Fatal(counts)
		}
	}
}

func TestAffinityReadSelection(t *testing.T) {
	e := testEdge(t)
	order := cacheRead()
	order.URL.Path = "/rest/v1/sbi_orders"
	order.URL.RawQuery = "order=placed_at.desc&limit=10"
	if e.EnableAffinity() == nil || e.ConfigureReadCache("sbi_products") != nil || e.EnableCommerce() != nil || e.readRanking(order) != "" || e.EnableAffinity() != nil {
		t.Fatal("opt-in")
	}
	if e.readRanking(order) != rankSeats("AC", "orders:synthetic") {
		t.Fatal("session")
	}
	order.Header.Del("X-SBI-Read-Consistency")
	if e.readRanking(order) != "" || e.readRanking(httptest.NewRequest("POST", "/rest/v1/rpc/sbi_buy", nil)) != "" {
		t.Fatal("private or write ranked")
	}
	product := cacheRead()
	expected := rankSeats("AC", "category:4")
	if e.readRanking(product) != expected {
		t.Fatal("category")
	}
	product.URL.RawQuery = "offset=24&limit=12&category=eq.4&order=id"
	if e.readRanking(product) != expected {
		t.Fatal("page moved")
	}
	product.URL.RawQuery += "&category=eq.4"
	if e.readRanking(product) != "" {
		t.Fatal("duplicate category")
	}
	e.refresh(t.Context())
	for _, s := range []string{"A", "C"} {
		e.cache[s] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(s)) })
	}
	call := func(want string) {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, cacheRead())
		if w.Code != 200 || w.Body.String() != want {
			t.Fatalf("got %d %s want %s", w.Code, w.Body.String(), want)
		}
	}
	home, other := expected[:1], expected[1:]
	call(home)
	call(home)
	e.limits.MaxPerSeat = 1
	if s, status := e.admitRanked(t.Context(), false, expected); s != home || status != 200 {
		t.Fatal(s, status)
	}
	call(other)
	e.finish(home)
	call(home)
	if err := e.change(t.Context(), "hold", home); err != nil {
		t.Fatal(err)
	}
	call(other)
	if err := e.change(t.Context(), "release", home); err != nil {
		t.Fatal(err)
	}
	call(home)
	delete(e.health, home)
	call(other)
}

func TestAffinityQueuedDrain(t *testing.T) {
	e := testEdge(t)
	e.refresh(t.Context())
	e.limits = Limits{MaxInflight: 1, MaxQueue: 1, QueueTimeout: time.Second * 3}
	first, code := e.admitRanked(t.Context(), false, "CA")
	if first != "C" || code != 200 {
		t.Fatal(first, code)
	}
	admitted := make(chan string, 1)
	go func() { seat, _ := e.admitRanked(t.Context(), false, "AC"); admitted <- seat }()
	waitQueue(t, e, 1, "")
	if err := e.change(t.Context(), "hold", "A"); err != nil {
		t.Fatal(err)
	}
	e.finish(first)
	if seat := <-admitted; seat != "C" {
		t.Fatal(seat)
	}
	e.finish("C")
}

func TestBalanceRanking(t *testing.T) {
	e := testEdge(t)
	if e.EnableBalancedAffinity() == nil || e.ConfigureReadCache("sbi_products") != nil || e.EnableCommerce() != nil || e.EnableBalancedAffinity() != nil {
		t.Fatal("opt in")
	}
	e.refresh(t.Context())
	e.active["C"] = 5
	e.active["A"] = 42
	if e.balanceRanking(time.Now(), "AC") != "AC" {
		t.Fatal("premature spill")
	}
	e.active["A"]++
	if e.balanceRanking(time.Now(), "AC") != "CA" {
		t.Fatal("did not spill")
	}
	e.held = "C"
	if e.balanceRanking(time.Now(), "AC") != "AC" {
		t.Fatal("held seat")
	}
}
