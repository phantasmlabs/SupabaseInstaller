package nodeapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haapps"
)

type stopAppRuntime struct {
	calls int
	err   error
}

func (s *stopAppRuntime) Apply(ctx context.Context, q contracts.HAAppRequest) error {
	if q.Action != "stop" || ctx.Err() != nil {
		return errors.New("unexpected action or cancelled request")
	}
	s.calls++
	return s.err
}

func (*stopAppRuntime) Logs(context.Context, contracts.HAAppRequest) (contracts.HAAppLogs, error) {
	panic("unexpected log request during stop")
}

func TestAppRuntimeBoundToAgentAndPlacement(t *testing.T) {
	t.Setenv("NODE_HA_APPS", "0")
	root := t.TempDir()
	op := ownershipRequest(t)
	q := contracts.HAAppRequest{
		ID: op.ID, PrimaryID: op.PrimaryID, SeedID: op.SeedID, StandbyID: op.StandbyID, SystemID: op.SystemID,
		DCS: op.DCS, Rest: 1, Functions: 1, Pool: 2, Hosts: []string{"writer-a", "writer-b", "writer-c"},
	}
	ws := q.DCS.Workspace
	if err := os.Mkdir(filepath.Join(root, ".ha-work-"+ws.NodeID), 0700); err != nil {
		t.Fatal(err)
	}
	fake := &stopAppRuntime{}
	created := 0
	newRuntime := func(path string) appRuntime {
		if path != root {
			t.Fatal("unexpected agent root")
		}
		created++
		return fake
	}
	runtimes := workloadRuntimes{app: newRuntime}
	challenge := strings.Repeat("a", 64)
	request := func(generation int64, logs bool, want int) {
		t.Helper()
		body, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		path := HAAppPath
		if logs {
			path = HAAppLogPath
		}
		r := httptest.NewRequestWithContext(t.Context(), "POST", path, bytes.NewReader(body))
		r.Header.Set(IDHeader, ws.NodeID)
		r.Header.Set(GenerationHeader, strconv.FormatInt(generation, 10))
		r.Header.Set(HAChallengeHeader, challenge)
		r.Header.Set("Content-Type", "application/json")
		runtimes.haEndpoint(ws.NodeID, generation, nil, &checkHost{}, root).ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got HTTP %d, want %d", w.Code, want)
		}
		receipt := ""
		if want == 204 {
			receipt = HAAppReceipt(challenge, nil, body)
		}
		if w.Header().Get(HAReceiptHeader) != receipt {
			t.Fatal("incorrect app receipt")
		}
	}
	q.Action = "check"
	request(ws.Generation, false, 404)
	q.Action, q.DCS.Action = "stop", "stop"
	request(ws.Generation+1, false, 400)
	request(ws.Generation, true, 400)
	// Cleanup remains available even when starts are disabled. A failed
	// cleanup is retryable only for the exact same placement.
	fake.err = errors.New("stop failed")
	request(ws.Generation, false, 409)
	fake.err = nil
	q.Rest++
	request(ws.Generation, false, 409)
	q.Rest--
	request(ws.Generation, false, 204)
	if created != 2 || fake.calls != 2 {
		t.Fatalf("runtime constructed %d times, invoked %d", created, fake.calls)
	}
}

func TestDockerAppRuntimeDefaults(t *testing.T) {
	for _, flag := range []string{"0", "1"} {
		t.Setenv("NODE_HA_READ_REPLICAS", flag)
		t.Setenv("NODE_HA_APP_LOGS", flag)
		r, ok := dockerAppRuntime("/agent").(haapps.Runner)
		if !ok || r.Root != "/agent" || r.ReadReplicas != (flag == "1") || r.LocalLogs != (flag == "1") {
			t.Fatal("unexpected default runtime or feature flags")
		}
	}
}
