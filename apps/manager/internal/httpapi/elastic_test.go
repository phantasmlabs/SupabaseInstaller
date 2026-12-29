package httpapi

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/nodes"
	"testing"
	"time"
)

func TestElasticSnapshot(t *testing.T) {
	const path = "/api/ha/elastic"
	disabled, db, cipher := newNodeHTTPClient(t)
	disabled.request(t, "GET", path, nil, 404, "")
	file := filepath.Join(t.TempDir(), "status.json")
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	router := NewRouter(RouterOptions{ElasticSnapshot: file, Nodes: nodes.New(db, cipher, 8000, 8999), Auth: AuthOptions{Service: auth.NewService(db, hasher, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin, SecureCookies: true}})
	anon := nodeHTTPClient{handler: router, origin: nodeTestOrigin}
	anon.request(t, "GET", path, nil, 401, "UNAUTHENTICATED")
	client := disabled
	client.handler = router
	session := client.request(t, "GET", "/api/session", nil, 200, "").Body.String()
	if !strings.Contains(session, `"elastic":true`) || !strings.Contains(session, `"clusterEdition":true`) || strings.Contains(session, "haPreflight") {
		t.Fatal("unexpected cluster capabilities")
	}
	client.request(t, "GET", "/api/nodes", nil, 200, "")
	for _, resource := range []string{"preflight", "reservations", "allocations", "servers", "stages", "recoveries"} {
		client.request(t, "GET", "/api/ha/"+resource, nil, 404, "")
		client.request(t, "POST", "/api/ha/"+resource, "{}", 404, "")
	}
	client.request(t, "GET", path, nil, 503, "ELASTIC_UNAVAILABLE")
	put := func(data string) {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := `{"at":%d,"nodes":[],"events":[],"services":[],"namespace":"lab","application":"shop","cluster":"lab-id","signal":"hold"}`
	placement := `"workloads":[{"role":"rest","running":2,"ready":1}]`
	put(strings.Replace(fmt.Sprintf(base, time.Now().Unix()), `"nodes":[]`, `"nodes":[{"name":"node-b",`+placement+`}]`, 1))
	if !strings.Contains(client.request(t, "GET", path, nil, 200, "").Body.String(), placement) {
		t.Fatal("missing per-node workloads")
	}
	for _, age := range []int64{0, 150} {
		put(fmt.Sprintf(base, time.Now().Unix()-age))
		res := client.request(t, "GET", path, nil, 200, "")
		if !strings.Contains(res.Body.String(), fmt.Sprintf(`"stale":%t`, age > 120)) || !strings.Contains(res.Body.String(), "shop") {
			t.Fatal(res.Body.String())
		}
	}
	put(strings.Replace(fmt.Sprintf(base, time.Now().Unix()), "{", `{"password":"never-return",`, 1))
	res := client.request(t, "GET", path, nil, 503, "ELASTIC_UNAVAILABLE")
	if strings.Contains(res.Body.String(), "never-return") {
		t.Fatal("secret exposed")
	}
}
