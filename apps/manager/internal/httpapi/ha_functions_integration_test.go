//go:build integration

package httpapi

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func liveFunctionRollback(t *testing.T, c *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), p contracts.HAPrimary, writers []contracts.HAWriter, stop func()) {
	path := serverList + "/" + p.ServerID + "/functions"
	upload := func(label string) string {
		src := `Deno.serve(async req=>new Response("` + label + `:"+await req.text()))`
		for range 2 {
			c.request(t, "POST", path, map[string]string{"name": "echo", "source": src}, 204, "")
		}
		return fmt.Sprintf("%x", sha256.Sum256([]byte(src)))
	}
	choose := func(expected, next string, status int) {
		code := ""
		if status != 204 {
			code = "HA_FUNCTION_CONFLICT"
		}
		c.request(t, "POST", path+"/select", map[string]string{"name": "echo", "expected": expected, "sha256": next}, status, code)
	}
	first, second := upload("previous"), upload("selected")
	choose("", first, 204)
	choose(first, second, 204)
	choose(first, "", 409)
	c.handler = reopen()
	response := c.request(t, "GET", path, nil, 200, "")
	if strings.Contains(response.Body.String(), "Deno.serve") {
		t.Fatal("source in response")
	}
	versions := bootstrapReply[struct{ Versions []contracts.HAFunctionVersion }](t, response).Versions
	if len(versions) != 2 {
		t.Fatal("unexpected versions")
	}
	for _, v := range versions {
		if v.Active != (v.SHA256 == second) {
			t.Fatal("selection lost")
		}
	}
	for _, label := range []string{"selected", "previous"} {
		heartbeat()
		startLiveApps(t, c, reopen, heartbeat, p, writers, "C")
		if rows := liveApps(t, c); len(rows) != 1 || !rows[0].RequireJWT {
			t.Fatal("missing JWT protection")
		}
		token := bootstrapReply[struct {
			Token     string
			ExpiresAt time.Time
		}](t, c.request(t, "POST", path+"/token", map[string]string{"password": "correct horse battery staple"}, 200, ""))
		if token.Token == "" || !token.ExpiresAt.After(time.Now()) || time.Until(token.ExpiresAt) > 5*time.Minute {
			t.Fatal("bad token lifetime")
		}
		const probe = `
import sys,urllib.request,urllib.error
token=sys.stdin.read()
for host in ['managed-gateway:8080/functions/v1','functions-c-1:9000','functions-c-2:9000']:
    req=urllib.request.Request('http://'+host+'/echo/test',data=b'private-sample')
    try:
        urllib.request.urlopen(req,timeout=5)
        raise AssertionError('unauthenticated invocation')
    except urllib.error.HTTPError as e:
        assert e.code==401
    req.add_header('Authorization','Bearer '+token)
    assert urllib.request.urlopen(req,timeout=10).read()==(sys.argv[1]+':private-sample').encode()
`
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		cmd := exec.CommandContext(ctx, "docker", "exec", "-i", "sbi-ha-"+p.ServerID+"-pg-b", "python3", "-c", probe, label)
		cmd.Stdin = strings.NewReader(token.Token)
		err := cmd.Run()
		cancel()
		if err != nil {
			t.Fatal("wrong function response", label)
		}
		t.Log("Verified function via gateway and both Edge replicas", label)
		if label == "selected" {
			choose(second, first, 409)
			c.request(t, "DELETE", path+"/echo/"+second, nil, 409, "HA_FUNCTION_CONFLICT")
		}
		stop()
		if label == "selected" {
			choose(second, first, 204)
		} else {
			for range 2 {
				c.request(t, "DELETE", path+"/echo/"+second, nil, 204, "")
			}
			choose(first, "", 204)
			c.request(t, "DELETE", path+"/echo/"+first, nil, 204, "")
			if rows := bootstrapReply[struct{ Versions []contracts.HAFunctionVersion }](t, c.request(t, "GET", path, nil, 200, "")); len(rows.Versions) != 0 {
				t.Fatal("history still visible")
			}
		}
	}
}
