//go:build integration

package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	agent "supabase-manager/apps/provisioner/integration"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

func bootstrapReply[T any](t *testing.T, reply *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(reply.Body.Bytes(), &v); err != nil {
		t.Fatal("invalid bootstrap fixture response")
	}
	return v
}

// Redirect only the enrolled addresses to this test's loopback listeners.
// Enrollment, peer identities, heartbeat and staging use the real handlers.
func bootstrapAgents(t *testing.T, admin nodeHTTPClient, endpoints map[string]string, faults *stageFaults) [3]*agent.Agent {
	t.Helper()
	var agents [3]*agent.Agent
	public := nodeHTTPClient{handler: admin.handler}
	for i, id := range []string{"a", "b", "c"} {
		address := fmt.Sprintf("10.%d.1.1:9443", i+1)
		key, err := nodeidentity.NewAgent(id, address, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		input := nodes.Registration{ID: id, Address: address, FailureDomain: "az-" + id, Fingerprint: nodeidentity.Fingerprint(key.Certificate)}
		invite := bootstrapReply[nodes.Invitation](t, admin.request(t, "POST", nodeInvitations, input, 201, ""))
		proof, err := key.Enroll(id, 1, invite.Token)
		if err != nil {
			t.Fatal(err)
		}
		grant := bootstrapReply[nodeidentity.Grant](t, public.request(t, "POST", nodeidentity.EnrollmentPath, proof, 200, ""))
		cfg, err := nodeidentity.PeerTLS(id, address, 1, key, grant.ManagerCertificate, true, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		agents[i] = agent.New(t, id, 1, false)
		handler := agents[i].Handler
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == nodeapi.HASeedPath {
				faults.interceptSeed(t, id, handler, w, r)
				return
			}
			if id == "c" && faults.intercept(t, handler, w, r) {
				return
			}
			handler.ServeHTTP(w, r)
		}))
		server.TLS = cfg
		server.StartTLS()
		t.Cleanup(server.Close)
		endpoints[address] = server.Listener.Addr().String()
	}
	return agents
}

func TestStageBootstrapFixture(t *testing.T) { runBootstrapFixture(t, false) }
func TestAllocatedBootstrapFixture(t *testing.T) {
	if os.Getenv("HA_DUAL_GATEWAY_TEST") == "1" && (os.Getenv("HA_GATEWAY_TEST") != "1" || os.Getenv("HA_FUNCTION_TEST") == "1" || os.Getenv("HA_PG_SWITCH_TEST") == "1") {
		t.Fatal("dual gateway fixture requires HA_GATEWAY_TEST and separate function and switch tests")
	}
	if os.Getenv("HA_FUNCTION_TEST") == "1" && (os.Getenv("HA_GATEWAY_TEST") != "1" || os.Getenv("HA_PG_SWITCH_TEST") == "1") {
		t.Fatal("function fixture requires managed gateway and switch test disabled")
	}
	if os.Getenv("HA_GATEWAY_TEST") == "1" && os.Getenv("HA_APP_TEST") != "1" {
		t.Fatal("gateway fixture requires managed applications")
	}
	if os.Getenv("HA_APP_TEST") == "1" && os.Getenv("HA_WRITER_IMAGE") == "" {
		t.Fatal("app test requires private writers")
	}
	if (os.Getenv("HA_PG_SWITCH_TEST") == "1" || os.Getenv("HA_WRITER_IMAGE") != "") && (os.Getenv("HA_PG_STANDBY_IMAGE") == "" || os.Getenv("HA_DCS_TEST_IMAGE") == "") {
		t.Fatal("switch fixture requires DCS, seed, primary and standby images")
	}
	runBootstrapFixture(t, true)
}

func runBootstrapFixture(t *testing.T, persistent bool) {
	databasePath := filepath.Join(t.TempDir(), "manager.db")
	var db *store.Store
	endpoints := map[string]string{}
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	serverCipher := cipher
	openManager := func() http.Handler {
		t.Helper()
		if db != nil {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		db, err = store.Open(databasePath)
		if err != nil {
			t.Fatal(err)
		}
		registry := nodes.New(db, cipher, 5429, 5432)
		registry.RouteIntegrationDial(func(ctx context.Context, network, address string) (net.Conn, error) {
			endpoint, ok := endpoints[address]
			if !ok {
				return nil, errors.New("unknown fixture peer")
			}
			return (&net.Dialer{}).DialContext(ctx, network, endpoint)
		})
		hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
		return NewRouter(RouterOptions{Nodes: registry, HAReservations: db, HACipher: serverCipher,
			Projects: ProjectOptions{Projects: project.NewService(db, func() string { return "standalone-project" }, time.Now), Installer: &fakeInstaller{}, Lifecycle: &fakeLifecycle{}},
			Auth:     AuthOptions{Service: auth.NewService(db, hasher, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin, SecureCookies: true}})
	}
	admin := authenticatedHTTPClient(t, openManager())
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})
	var faults stageFaults
	agents := bootstrapAgents(t, admin, endpoints, &faults)
	placements := [3]haconfig.Placement{{NodeID: "a", WriterPort: 5432}, {NodeID: "b", WriterPort: 5432}, {NodeID: "c"}}
	heartbeat := func() {
		t.Helper()
		for _, seat := range placements {
			admin.request(t, "POST", "/api/nodes/"+seat.NodeID+"/heartbeat", map[string]int{"generation": 1}, 204, "")
		}
	}
	heartbeat()

	const holds = "/api/ha/reservations"
	plan := bootstrapReply[contracts.HAInventory](t, admin.request(t, "GET", "/api/ha/preflight", nil, 200, "")).Example
	plan.Ingress.HTTPHost, plan.Ingress.SQLHost, plan.Ingress.WriterHost = "api.example.test", "sql.example.test", "writer.example.test"
	plan.AllowWritePause = true
	plan.Budget.MaxConnections, plan.Budget.PoolerInternal = 64, 1
	for i := range plan.Services {
		plan.Services[i].Pool = min(plan.Services[i].Pool, 1)
		if os.Getenv("HA_APP_TEST") == "1" && os.Getenv("HA_PG_SWITCH_TEST") != "1" && (plan.Services[i].Name == "postgrest" || plan.Services[i].Name == "functions") {
			plan.Services[i].Replicas[2] = 2
		}
	}
	for i, m := range placements {
		plan.Members[i].NodeID, plan.Members[i].Generation, plan.Members[i].Writer = m.NodeID, 1, m.WriterPort != 0
	}
	r := bootstrapReply[contracts.HAReservation](t, admin.request(t, "POST", holds, plan, 201, ""))
	action := holds + "/" + r.ID
	want, err := haconfig.Render("sbi-ha-"+r.ID, "strict_sync", 64, false, placements)
	if err != nil {
		t.Fatal(err)
	}
	verified := bootstrapReply[contracts.HAVerification](t, admin.request(t, "POST", action+"/verify", nil, 200, ""))
	wantJSON, err := json.Marshal(want)
	gotJSON, gotErr := json.Marshal(verified.DatabasePreview)
	if err != nil || gotErr != nil || !verified.Verified || verified.Report.DeploymentAllowed || !bytes.Equal(gotJSON, wantJSON) {
		t.Fatal("reservation verification did not produce the isolated fixture plan")
	}
	stage := bootstrapReply[contracts.HAStage](t, admin.request(t, "POST", action+"/stage", nil, 201, ""))
	attempt := "/api/ha/stages/" + stage.ID
	var files [3]string
	for i, peer := range agents {
		files[i] = filepath.Join(peer.Root, ".ha-stage-"+placements[i].NodeID, r.ID+"-"+stage.ID+".json")
	}
	emit := os.Getenv("SBI_HA_EMIT_FIXTURE") == "1"
	var allocation contracts.HAAllocation
	var server *contracts.HAServer
	const allocations = "/api/ha/allocations"
	target := allocations + "/" + r.ID
	var protocolErr error
	var retainedDCS bool
	defer func() {
		faults.blockCleanup.Store(false)
		heartbeat()
		admin.request(t, "DELETE", attempt, nil, 204, "")
		for i, name := range files {
			if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) || agents[i].Calls.Load() != 0 {
				t.Fatalf("seat %d retained a staged file or invoked runtime", i)
			}
		}
		if active, err := db.HAStages(t.Context()); err != nil || len(active) != 0 {
			t.Fatal("unfinished stage after cleanup")
		}
		if retainedDCS {
			return
		}
		if allocation.ID != "" {
			if server != nil {
				retireBootstrapServer(t, &admin, openManager, *server)
				if _, err := db.HAServerEnvelope(t.Context(), *server); !errors.Is(err, store.ErrNotFound) {
					t.Fatal("retired server still has project keys")
				}
			}
			admin.request(t, "DELETE", target, nil, 204, "")
			admin.request(t, "DELETE", target, nil, 204, "")
			if len(fixtureServers(t, &admin)) != 0 {
				t.Fatal("released server still listed")
			}
			admin.request(t, "POST", attempt+"/allocate", nil, 409, "HA_ALLOCATION_CONFLICT")
			admin.request(t, "POST", target+"/verify", nil, 404, "HA_ALLOCATION_NOT_FOUND")
			if used, err := db.PortInUseOnNode(t.Context(), "a", 5432); err != nil || used {
				t.Fatal("released allocation retained port")
			}
		} else {
			admin.request(t, "DELETE", action, nil, 204, "")
		}
		if _, err := db.HAReservation(t.Context(), r.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("reservation was not released")
		}
		if protocolErr != nil {
			t.Fatal(protocolErr)
		}
		if emit && !t.Failed() {
			fmt.Printf("SBI_HA_RELEASED=%s\n", stage.ID)
		}
	}()
	admin.request(t, "DELETE", action, nil, 409, "HA_RESERVATION_CONFLICT")

	assemble := func() *haconfig.Preview {
		t.Helper()
		current, saved, err := db.HAStage(t.Context(), stage.ID)
		if err != nil || current != stage || !reflect.DeepEqual(saved, r) {
			t.Fatal("persisted staging evidence changed")
		}
		var raw [3][]byte
		for i, name := range files {
			raw[i], err = os.ReadFile(name)
			if err != nil {
				t.Fatalf("missing seat %d artifact", i)
			}
		}
		preview, err := habootstrap.Assemble(current, saved, raw, time.Now())
		if err != nil || !reflect.DeepEqual(preview, want) {
			t.Fatalf("unexpected assembled bootstrap preview: %v", err)
		}
		return preview
	}
	preview := assemble()
	if persistent {
		allocation = checkBootstrapAllocation(t, &admin, openManager, &faults, r, stage, files)
		reopenWithKeys := func(key *secrets.Cipher) *store.Store {
			serverCipher = key
			admin.handler = openManager()
			return db
		}
		current := checkBootstrapServer(t, &admin, &faults, allocation, func(s contracts.HAServer, raw []byte) {
			checkServerKeyRestart(t, &admin, db, cipher, databasePath, s, raw, reopenWithKeys)
		})
		server = &current
		preview, err = habootstrap.ServerDatabase(current, allocation)
		if err != nil || !reflect.DeepEqual(*preview, allocation.Database) {
			t.Fatal("server manifest did not select the allocated database")
		}
	}
	if !emit {
		if server != nil {
			checkWorkspaceRouting(t, &admin, openManager, heartbeat, &faults, *server, agents, preview)
			checkTrustDelivery(t, &admin, openManager, heartbeat, &faults, *server, agents, databasePath)
			if image := os.Getenv("HA_DCS_TEST_IMAGE"); image != "" {
				retainedDCS = true // etcd data intentionally prevents workspace removal and retirement.
				checkLiveDCS(t, &admin, openManager, heartbeat, *server, agents, image, &faults)
			}
		}
		return
	}
	var workspace *contracts.HAWorkspace
	if persistent && os.Getenv("SBI_HA_EMIT_WORKSPACE") == "1" {
		w := bootstrapReply[contracts.HAWorkspace](t, admin.request(t, "POST", serverList+"/"+r.ID+"/workspace", nil, 201, ""))
		workspace = &w
		defer func() {
			heartbeat()
			admin.request(t, "DELETE", "/api/ha/workspaces/"+w.ID, nil, 204, "")
		}()
		preview = readWorkspace(t, *server, w, agents, preview)
		admin.handler = openManager()
		heartbeat()
	}
	data, err := json.Marshal(struct {
		Preview      *haconfig.Preview      `json:"preview"`
		Stage        contracts.HAStage      `json:"stage"`
		ConfigSHA256 string                 `json:"configSha256,omitempty"`
		Server       *contracts.HAServer    `json:"server,omitempty"`
		Workspace    *contracts.HAWorkspace `json:"workspace,omitempty"`
	}{preview, stage, allocation.ConfigSHA256, server, workspace})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("SBI_HA_FIXTURE=%s\n", data)
	protocolErr = awaitBootstrapCleanup(heartbeat, func() {
		heartbeat()
		if persistent {
			current := bootstrapReply[contracts.HAAllocation](t, admin.request(t, "POST", target+"/verify", nil, 200, ""))
			if !reflect.DeepEqual(current, allocation) {
				t.Fatal("allocation changed on recheck")
			}
			live := bootstrapReply[contracts.HAServer](t, admin.request(t, "POST", serverList+"/"+r.ID+"/verify", nil, 200, ""))
			if !reflect.DeepEqual(live, *server) || habootstrap.ValidateServer(live, current) != nil {
				t.Fatal("server changed on recheck")
			}
			if workspace != nil {
				checked := bootstrapReply[contracts.HAWorkspace](t, admin.request(t, "POST", "/api/ha/workspaces/"+workspace.ID+"/verify", nil, 200, ""))
				if checked != *workspace {
					t.Fatal("workspace changed on recheck")
				}
			}
		} else {
			rechecked := bootstrapReply[contracts.HAStage](t, admin.request(t, "POST", attempt+"/verify", nil, 200, ""))
			if rechecked != stage {
				t.Fatal("verification did not return the original stage")
			}
			assemble()
		}
		fmt.Printf("SBI_HA_VERIFIED=%s\n", stage.ID)
	})
}

// A consumer can retry the same isolated bootstrap after a seed rollback.
// Only the test goroutine may issue requests or fail the test. EOF and invalid
// commands are reported after the real three-seat cleanup has run.
func awaitBootstrapCleanup(heartbeat, verify func()) error {
	commands := make(chan string)
	go func() {
		defer close(commands)
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			line := scanner.Text()
			commands <- line
			if line != "verify" {
				return
			}
		}
	}()
	timer := time.NewTicker(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			heartbeat()
		case command, ok := <-commands:
			if !ok {
				return errors.New("fixture input ended before cleanup")
			}
			switch command {
			case "verify":
				verify()
			case "cleanup":
				return nil
			default:
				return errors.New("invalid fixture command")
			}
		}
	}
}
