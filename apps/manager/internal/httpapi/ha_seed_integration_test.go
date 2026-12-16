//go:build integration

package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"

	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

// Drop only the first successful write receipt, after the Agent has shut
// down the initialized database. Neither the response nor the logs carry keys.
func (f *stageFaults) interceptSeed(t *testing.T, id string, handler http.Handler, w http.ResponseWriter, r *http.Request) {
	if id != "a" {
		t.Error("attempted seed delivery to a standby")
		w.WriteHeader(409)
		return
	}
	b, err := io.ReadAll(r.Body)
	defer clear(b)
	var op contracts.HASeedRequest
	if err != nil || json.Unmarshal(b, &op) != nil {
		t.Error("invalid seed delivery")
		w.WriteHeader(409)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	if op.Action != "initialize" {
		handler.ServeHTTP(w, r)
		return
	}
	if f.seedWrites.Add(1) != 1 {
		t.Error("replayed secret delivery")
		w.WriteHeader(409)
		return
	}
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, r)
	if reply.Code != 204 {
		t.Errorf("seed delivery before lost reply: %d", reply.Code)
	}
	w.WriteHeader(503)
}

func seedVolumes(t *testing.T, scope string) {
	fixtureVolumes(t, scope, "io.supabase-manager.ha.seed", []string{"-data-a", "-config-a"})
}
func fixtureVolumes(t *testing.T, scope, label string, suffixes []string) {
	for _, suffix := range suffixes {
		name := scope + suffix
		out, err := fixtureDocker("volume", "ls", "-q", "--filter", "name=^"+name+"$")
		if err != nil || len(out) != 0 {
			t.Fatal("temporary test volume name unavailable")
		}
		t.Cleanup(func() {
			out, err := fixtureDocker("volume", "ls", "-q", "--filter", "name=^"+name+"$", "--filter", "label="+label)
			if err != nil {
				t.Error("could not confirm test volume ownership")
				return
			}
			if strings.TrimSpace(string(out)) == name {
				if _, err := fixtureDocker("volume", "rm", name); err != nil {
					t.Error("temporary database volume cleanup failed")
				}
			}
		})
	}
}

func checkSeed(t *testing.T, c *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), s contracts.HAServer, d contracts.HADCS, f *stageFaults, previous contracts.HASeed) contracts.HASeed {
	t.Helper()
	target := serverList + "/" + s.ID + "/seed"
	heartbeat()
	if previous.ID == "" {
		seedVolumes(t, s.Scope)
		c.request(t, "POST", target, nil, 502, "HA_SEED_FAILED")
		c.handler = reopen()
		heartbeat()
		list := bootstrapReply[struct{ Seeds []contracts.HASeed }](t, c.request(t, "GET", "/api/ha/seeds", nil, 200, "")).Seeds
		if len(list) != 1 || list[0].State != "initializing" || list[0].SystemID != "" {
			t.Fatal("missing interrupted seed receipt")
		}
		previous = bootstrapReply[contracts.HASeed](t, c.request(t, "POST", target, nil, 201, ""))
		if previous.ID != list[0].ID || previous.State != "initialized" || previous.DCSID != d.ID || previous.WorkspaceID != d.WorkspaceID || !contracts.ValidPGSystemID(previous.SystemID) {
			t.Fatal("wrong database identity")
		}
	}
	for _, path := range []string{target + "/verify", target} {
		got := bootstrapReply[contracts.HASeed](t, c.request(t, "POST", path, nil, 200, ""))
		if got != previous || f.seedWrites.Load() != 1 {
			t.Fatal("database identity changed across restart")
		}
	}
	return previous
}
