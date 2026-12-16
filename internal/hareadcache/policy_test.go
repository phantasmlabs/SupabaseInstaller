package hareadcache

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	policyHeader = `{"typ":"JWT","alg":"HS256"}`
	policyClaims = `{"sub":"user-a","role":"authenticated","exp":200,"nbf":100,"iat":100,"iss":"issuer","aud":"users"}`
	policyPage   = "category=eq.0&order=id&limit=12&offset=0"
)

func testPolicyFixture() Policy {
	return Policy{Relation: "sbi_products", Secret: []byte(strings.Repeat("a", 40)), Issuer: "issuer", Audience: "users"}
}

func policyToken(secret []byte, header, body string) string {
	enc := base64.RawURLEncoding.EncodeToString
	raw := enc([]byte(header)) + "." + enc([]byte(body))
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(raw))
	return "Bearer " + raw + "." + enc(m.Sum(nil))
}

func policyRequest(p Policy) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/rest/v1/"+p.Relation+"?"+policyPage, nil)
	r.Header.Set("X-SBI-Read-Consistency", "eventual")
	r.Header.Set("Authorization", policyToken(p.Secret, policyHeader, policyClaims))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", "Go-http-client/1.1")
	r.Header.Set("Accept-Encoding", "gzip")
	return r
}

func TestPolicyAdmitsOnlyEquivalentCatalogPages(t *testing.T) {
	p := testPolicyFixture()
	now := time.Unix(100, 0)
	r := policyRequest(p)
	base, ok := p.Key(r, now)
	if !ok || len(base) != 64 {
		t.Fatal("expected authenticated cache key")
	}
	r.Header.Set("Authorization", policyToken(p.Secret, policyHeader, strings.ReplaceAll(strings.ReplaceAll(policyClaims, "user-a", "user-b"), `"users"`, `["other","users"]`)))
	r.URL.RawQuery = "select=*&limit=12&offset=0&category=eq.0&order=id"
	if got, ok := p.Key(r, now); !ok || got != base {
		t.Fatal("equivalent authorized requests did not coalesce")
	}
	seen := map[string]bool{}
	for category := 0; category < 100; category++ {
		for page := 0; page < 40; page++ {
			r.URL.RawQuery = fmt.Sprintf("category=eq.%d&order=id&limit=12&offset=%d", category, page*12)
			got, ok := p.Key(r, now)
			if !ok || seen[got] {
				t.Fatal("wrong admission or key collision", category, page)
			}
			seen[got] = true
		}
	}
	for _, change := range []func(*Policy){
		func(q *Policy) { q.Relation = "other" },
		func(q *Policy) { q.Secret = []byte(strings.Repeat("z", 40)) },
		func(q *Policy) { q.Issuer = "" },
		func(q *Policy) { q.Audience = "" },
	} {
		q := p
		change(&q)
		if got, ok := q.Key(policyRequest(q), now); !ok || got == base {
			t.Fatal("unrelated policies must be isolated")
		}
	}
}

func TestPolicyBypassesAmbiguousRequests(t *testing.T) {
	p := testPolicyFixture()
	now := time.Unix(100, 0)
	bypass := func(r *http.Request, reason string) {
		t.Helper()
		if key, ok := p.Key(r, now); ok || key != "" {
			t.Fatal("unexpected cache access", reason)
		}
	}
	for _, name := range []string{"Cookie", "Range", "Prefer", "Accept-Profile", "Content-Profile", "X-HTTP-Method-Override", "Cache-Control", "If-None-Match", "X-Forwarded-Host", "Authorization", "X-SBI-Read-Consistency", "Accept", "Accept-Encoding", "Content-Type"} {
		r := policyRequest(p)
		r.Header.Add(name, "other")
		bypass(r, name)
	}
	for _, q := range []string{"", policyPage + "&", policyPage + "&limit=10", policyPage + "&a=b", policyPage + "&select=*,orders(*)", policyPage + "&select=id", policyPage + "&or=(id.eq.1)", policyPage + "&order=id.desc",
		"category=eq.0&limit=12&offset=0", "category=eq.0&limit=12&order=id", "category=eq.1;role=admin&order=id&limit=1&offset=0",
		strings.Replace(policyPage, "eq.0", "eq.%30", 1), strings.Replace(policyPage, "eq.0", "eq.-1", 1),
		strings.Replace(policyPage, "12", "101", 1), strings.Replace(policyPage, "12", "0", 1), policyPage + "000", policyPage + ";x",
	} {
		r := policyRequest(p)
		r.URL.RawQuery = q
		bypass(r, q)
	}
	for _, path := range []string{"/rest/v1/sbi_orders", "/rest/v1/sbi_products/", "/rest/v1/rpc/sbi_buy", "/rest/v1//sbi_products"} {
		r := policyRequest(p)
		r.URL.Path = path
		bypass(r, path)
	}
	for _, method := range []string{"POST", "PATCH", "DELETE", "PUT", "HEAD", "get"} {
		r := policyRequest(p)
		r.Method = method
		bypass(r, method)
	}
	r := policyRequest(p)
	r.URL.RawPath = "/rest/v1/%73bi_products"
	bypass(r, "encoded path")
	r = policyRequest(p)
	r.Header.Del("X-SBI-Read-Consistency")
	bypass(r, "default consistency")
	r = policyRequest(p)
	r.Header.Set("X-SBI-Read-Consistency", "strong")
	bypass(r, "strong consistency")
	r = policyRequest(p)
	r.TransferEncoding = []string{"chunked"}
	bypass(r, "body")
	p.Relation = ""
	bypass(policyRequest(p), "disabled")
}

func TestPolicyAlwaysRevalidatesBearer(t *testing.T) {
	p := testPolicyFixture()
	r := policyRequest(p)
	check := func(auth string, at int64, want bool) {
		t.Helper()
		r.Header.Set("Authorization", auth)
		if _, ok := p.Key(r, time.Unix(at, 0)); ok != want {
			t.Fatalf("authorization at %d = %v, want %v", at, ok, want)
		}
	}
	good := r.Header.Get("Authorization")
	check(good, 100, true)
	check(good, 199, true)
	check(good, 200, false)
	check(good, 99, false)
	for _, bad := range []string{"", good + "=", good + ".", good + "\n", policyToken([]byte("wrong"), policyHeader, policyClaims)} {
		check(bad, 100, false)
	}
	for _, h := range []string{`{"alg":"none"}`, `{"alg":"RS256"}`, `{"alg":"HS256","crit":[]}`, `{"alg":"HS256","b64":false}`, `{"alg":"none","alg":"HS256"}`, policyHeader + " null"} {
		check(policyToken(p.Secret, h, policyClaims), 100, false)
	}
	for _, pair := range [][2]string{{"user-a", " "}, {"authenticated", "anon"}, {"authenticated", "service_role"}, {"issuer", "foreign"}, {"users", "foreign"}, {"200", `"200"`}, {"200", "null"}, {"200", "200.1"}, {`"nbf":100`, `"nbf":101`}, {`"iat":100`, `"iat":101`}, {`"sub":`, `"sub":"other","sub":`}, {`"role":`, `"role":"anon","role":`}} {
		check(policyToken(p.Secret, policyHeader, strings.Replace(policyClaims, pair[0], pair[1], 1)), 100, false)
	}
	p.Issuer, p.Audience = "", ""
	check(policyToken(p.Secret, policyHeader, `{"role":"authenticated","sub":"user-a","exp":200}`), 100, true)
	p.Secret = []byte("short")
	check(policyToken(p.Secret, policyHeader, policyClaims), 100, false)
}
