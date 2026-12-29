package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/backups"
	managerconfig "supabase-manager/apps/manager/internal/config"
	managerconfiguration "supabase-manager/apps/manager/internal/configuration"
	managerfunctions "supabase-manager/apps/manager/internal/functions"
	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/httpapi"
	"supabase-manager/apps/manager/internal/install"
	"supabase-manager/apps/manager/internal/lifecycle"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/ports"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/provisioner"
	managersecrets "supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/socialstate"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/apps/manager/webdist"
	"supabase-manager/internal/social"
)

func main() {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "probe-pair":
			if !probePair(os.Getenv("PUBLIC_ORIGIN")) {
				os.Exit(1)
			}
			return
		case "serve-pair":
			if servePair() != nil {
				os.Exit(1)
			}
			return
		case "serve-front":
			if serveFront() != nil {
				os.Exit(1)
			}
			return
		case "probe-worker":
			if !probeWorker() {
				os.Exit(1)
			}
			return
		}
	}
	if len(os.Args) > 1 && (os.Args[1] == "joint-seal" || os.Args[1] == "joint-open" || os.Args[1] == "joint-check-manager") {
		if jointArchive(os.Args[1:], os.Stdin, os.Stdout) != nil {
			slog.Error("joint recovery verification failed")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "backup-project-assets" || os.Args[1] == "restore-project-assets") {
		if projectAssetCommand(os.Args[1:], os.Stdin) != nil {
			slog.Error("project recovery assets unavailable or invalid")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "backup-control-plane" || os.Args[1] == "restore-control-plane") {
		if err := controlPlane(os.Args[1:], os.Stdin); err != nil {
			slog.Error("control-plane archive failed", "error", err)
			os.Exit(1)
		}
		return
	}
	cfg, err := managerconfig.Load()
	if err != nil {
		slog.Error("invalid manager configuration", "error", err)
		os.Exit(1)
	}

	if len(os.Args) > 1 && os.Args[1] == "audit-escrow-source" {
		if len(os.Args) != 3 || !auditEscrowSource(cfg, os.Args[2]) {
			slog.Error("inconsistent or unverified historical Manager credentials")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "inspect-rollback" {
		if !validUpgradeKey(cfg, os.Stdin) || !previewRollback(cfg, os.Args[2]) {
			slog.Error("rollback refused, preserve both Manager volumes")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "inspect-upgrade" {
		if inspectUpgrade(cfg, os.Stdin, os.Stdout) != nil {
			slog.Error("Installer inspection stopped: check catalog, credentials, binding, revisions and pending work")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "stage-upgrade" || os.Args[1] == "stage-rollback" || os.Args[1] == "stage-rollback-monitor") {
		input, e := stagingInput(cfg)
		if e != nil {
			slog.Error("staging requires its own verified credential input")
			os.Exit(1)
		}
		defer input.Close()
		if err := stageCatalog(cfg, os.Args[1:], input); err != nil {
			slog.Error("offline Installer staging stopped", "reason", err)
			os.Exit(1)
		}
		slog.Info("offline catalog verified and staged, original retained")
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "seal-volume" {
		if sealVolume(cfg) != nil {
			slog.Error("cannot seal Manager volume")
			os.Exit(1)
		}
		return
	}
	prepare := len(os.Args) > 1 && os.Args[1] == "prepare-ha-workload"
	if prepare && (cfg.Mode != "cluster" || len(os.Args) != 5) {
		slog.Error("cluster mode required: manager prepare-ha-workload realtime|singleton SERVER_ID NEW_ABSOLUTE_FILE")
		os.Exit(1)
	}
	correctX := len(os.Args) > 1 && os.Args[1] == "correct-x-oauth"
	if correctX && (cfg.Mode != "standalone" || len(os.Args) != 5 || os.Args[4] != "--confirm-oauth2") {
		slog.Error("usage in standalone mode: correct-x-oauth PROJECT_ID APPLIED_REVISION --confirm-oauth2")
		os.Exit(1)
	}
	if len(os.Args) > 1 && !prepare && !correctX && os.Args[1] != "plan-ha-seat-backup" && os.Args[1] != "rotate-ha-password" {
		slog.Error("unknown Manager command")
		os.Exit(1)
	}
	if len(os.Args) == 1 {
		standby := os.Getenv("MANAGER_FAILOVER") == "1"
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		lock, e := acquireWorker(ctx, cfg.DatabasePath, standby)
		cancel()
		if e != nil {
			if errors.Is(e, context.Canceled) {
				return
			}
			slog.Error("manager worker lock unavailable")
			os.Exit(1)
		}
		defer lock.Close()
	}
	if os.Getenv("MANAGER_VOLUME_ID") != "" || os.Getenv("MANAGER_RELOCATABLE") != "" {
		if os.Getenv("MANAGER_RELOCATABLE") != "1" || checkVolume(cfg, false) != nil || !cfg.SecureCookies || !strings.HasPrefix(cfg.PublicOrigin, "https://") || (os.Getenv("SOCIAL_GATEWAY_ORIGIN") != "" && os.Getenv("SOCIAL_ETCD_ENDPOINTS") == "") {
			slog.Error("relocatable Manager requires a sealed cluster database, HTTPS and external grants for social login")
			os.Exit(1)
		}
	}
	openDB := store.Open
	if os.Getenv("MANAGER_RELOCATABLE") == "1" {
		openDB = store.OpenRelocatable
	}
	if cfg.ExpectExisting && !existingCatalog(cfg) {
		slog.Error("expected a staged Manager catalog, refusing setup or in-place migration")
		os.Exit(1)
	}
	database, err := openDB(cfg.DatabasePath)
	if err != nil {
		slog.Error("open manager database", "error", err)
		os.Exit(1)
	}
	defer database.Close()
	staged, err := stagePresent(database.DB())
	if err != nil || (cfg.ExpectExisting || staged) && (!verifyStage(database.DB(), cfg) || !stageIdentity(database, cfg)) {
		slog.Error("staged Manager credentials or project binding changed")
		os.Exit(1)
	}
	held, err := preservedProjects(database.DB(), cfg)
	if err != nil || len(held) > 0 && (!cfg.ExpectExisting || !staged || os.Getenv("SBI_UPGRADE_GATE") == "") {
		slog.Error("preserved projects require the original staged Installer and stopped bindings")
		os.Exit(1)
	}
	if pin := os.Getenv("SBI_UPGRADE_GATE"); pin != "" {
		if !cfg.ExpectExisting || !staged {
			slog.Error("maintenance requires an existing staged catalog")
			os.Exit(1)
		}
		wait, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := awaitUpgradeRelease(wait, cfg, pin)
		stop()
		if errors.Is(err, context.Canceled) {
			return // close SQLite and release the lease on a rollback from maintenance
		}
		if err != nil {
			slog.Error("Installer approval missing or changed, administration has not started")
			os.Exit(1)
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "plan-ha-seat-backup" {
		if len(os.Args) != 6 || cfg.Mode != "cluster" {
			slog.Error("manager plan-ha-seat-backup SERVER HOLD RUN SEAT requires cluster mode")
			os.Exit(1)
		}
		j := store.HAShutdown{Server: os.Args[2], Hold: os.Args[3], Run: os.Args[4]}
		q, e := (hapreflight.Reservations{Store: database}).StoppedSeatPlan(context.Background(), j, os.Args[5])
		if e != nil || json.NewEncoder(os.Stdout).Encode(q) != nil {
			slog.Error("stopped seat unavailable")
			os.Exit(1)
		}
		return
	}
	cipher, err := managersecrets.NewCipher(cfg.MasterEncryptionKey)
	if err != nil {
		slog.Error("initialize encryption", "error", err)
		os.Exit(1)
	}
	if len(os.Args) > 1 && os.Args[1] == "rotate-ha-password" {
		if cfg.Mode != "cluster" || rotateHAPassword(context.Background(), database, cipher, cfg.DatabasePath, os.Args[2:]) != nil {
			slog.Error("HA password change not confirmed. Keep maintenance active and verify the run, seats and configuration before retrying.")
			os.Exit(1)
		}
		return
	}
	if prepare {
		if err := prepareHAWorkload(context.Background(), database, cipher, os.Args[2], os.Args[3], os.Args[4]); err != nil {
			slog.Error("could not prepare HA workload credentials; check the project, master key and new file path")
			os.Exit(1)
		}
		return
	}
	now := time.Now
	adminAuth := auth.NewService(database, auth.NewPasswordHasher(auth.DefaultParams), rand.Reader, now).WithCipher(cipher)
	if cfg.RequireAdminMFA {
		adminAuth.RequireAdminMFA()
	}
	operations := operation.NewService(database, randomID, now)
	projects := project.NewServiceWithCipher(database, randomID, now, cipher)
	authAdmin := authadmin.New(database, cipher, &http.Client{Timeout: 20 * time.Second}, authadmin.GatewayAtHost("host.docker.internal"))
	if os.Getenv("SBI_LOCAL_AUTH_SOCKET") == "1" {
		authAdmin.LocalAdminDir = "/run/sbi-auth"
	}
	provisionerHTTP := &http.Client{Timeout: provisioner.DefaultRequestTimeout}
	provisionerClient := provisioner.NewClient(cfg.ProvisionerURL, cfg.ProvisionerToken, provisionerHTTP)
	if correctX {
		revision, parseErr := strconv.ParseInt(os.Args[3], 10, 64)
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
		defer cancel()
		current, lookupErr := projects.Get(ctx, os.Args[2])
		if parseErr != nil || revision < 1 || lookupErr != nil {
			slog.Error("invalid project or revision")
			os.Exit(1)
		}
		allocator := ports.NewAllocatorWithContextProbe(database, cfg.PortRangeStart, cfg.PortRangeEnd, ports.NetworkProbe{}, provisionerClient)
		orchestrator := managerconfiguration.NewOrchestrator(database, operations, allocator, provisionerClient, cipher, now)
		op, snapshot, err := orchestrator.QueueXMigration(ctx, current.ID, revision)
		if err != nil {
			slog.Error("X correction rejected. Check the applied revision, provider configuration and active operations.")
			os.Exit(1)
		}
		slog.Info("X correction queued", "operation", op.ID)
		result, err := orchestrator.Run(ctx, current, op, snapshot)
		if err != nil || result.Status != operation.Succeeded {
			slog.Error("X correction did not complete. Check operation details.", "operation", op.ID)
			os.Exit(1)
		}
		slog.Info("X correction applied", "operation", op.ID)
		return
	}
	authAdmin.Reporter = provisionerClient
	functionSpool, err := managerfunctions.NewSpool(cfg.FunctionUploadSpoolDir)
	if err != nil {
		slog.Error("initialize function upload spool", "error", err)
		os.Exit(1)
	}
	var nodeService *nodes.Service
	var nativeStore hapreflight.ReservationStore
	if cfg.Mode == "cluster" {
		native, auto, err := nativeHAConfig(database.DB(), os.Getenv)
		if err != nil {
			slog.Error("initialize native HA", "error", err)
			os.Exit(1)
		}
		nodeService = nodes.New(database, cipher, cfg.PortRangeStart, cfg.PortRangeEnd)
		ctx, cancel := context.WithCancel(context.Background())
		var workers sync.WaitGroup
		workers.Go(func() { nodeService.Run(ctx) })
		if native {
			nativeStore = database
			reservations := hapreflight.Reservations{Store: nativeStore, Agent: nodeService, Checks: hapreflight.New(nodeService, nil, nil), Cipher: cipher, AutoPrepareTrust: os.Getenv("HA_AUTO_PREPARE_TRUST") == "1"}
			workers.Go(func() { reservations.RunCleanup(ctx) })
			if auto.Server != "" {
				workers.Go(func() { reservations.RunAutoscale(ctx, auto) })
			}
		}
		defer func() { cancel(); workers.Wait() }()
	}
	projects.Nodes = nodeService
	backupManager := backups.New(database, operations, provisionerClient)
	backupManager.Nodes = nodeService
	if err := backupManager.Resume(context.Background()); err != nil {
		slog.Error("resume database backup checks failed")
	}
	if cfg.BackupSchedule != nil {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			backupManager.RunSchedule(ctx, *cfg.BackupSchedule)
		}()
		defer func() { cancel(); <-done }()
	}
	authAdmin.Nodes = nodeService
	functionManager := managerfunctions.NewService(database, operations, functionSpool, provisionerClient, now)
	functionManager.Nodes = nodeService
	if err := functionManager.Resume(context.Background(), projects.Get); err != nil {
		slog.Error("resume functions operations failed", "error", err)
	}
	allocator := ports.NewAllocatorWithContextProbe(database, cfg.PortRangeStart, cfg.PortRangeEnd, ports.NetworkProbe{}, provisionerClient)
	installer := install.NewOrchestrator(database, operations, allocator, cipher, provisionerClient, install.CryptoGenerator{Random: rand.Reader, Now: now}, now)
	configurationManager := managerconfiguration.NewOrchestrator(database, operations, allocator, provisionerClient, cipher, now)
	installer.Nodes = nodeService
	configurationManager.Nodes = nodeService
	if err := configurationManager.Resume(context.Background(), projects.Get); err != nil {
		slog.Error("resume configuration operations failed", "error", err)
	}
	{
		ctx, cancel := context.WithCancel(context.Background())
		var upgrade sync.WaitGroup
		upgrade.Go(func() { configurationManager.RunBackupIdentityUpgrade(ctx, provisionerClient) })
		defer func() { cancel(); upgrade.Wait() }()
	}
	// Resume is durable: a worker whose lease expired while the process was
	// unavailable is retried by this scheduler once the lease can be acquired.
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			backupManager.Nodes = nodeService
			if err := backupManager.Resume(context.Background()); err != nil {
				slog.Error("scheduled database backup checks failed")
			}
			if err := configurationManager.Resume(context.Background(), projects.Get); err != nil {
				slog.Error("scheduled configuration resume failed", "error", err)
			}
			if err := functionManager.Resume(context.Background(), projects.Get); err != nil {
				slog.Error("scheduled functions resume failed", "error", err)
			}
		}
	}()
	lifecycleManager := lifecycle.NewService(database, operations, provisionerClient)
	lifecycleManager.Nodes = nodeService
	var gateway *http.Server
	binding := os.Getenv("K3S_SOCIAL_BINDING_FILE")
	if projectFile := os.Getenv("CLUSTER_PROJECT_BINDING_FILE"); projectFile != "" {
		if cfg.Mode != "cluster" || binding != "" || os.Getenv("HA_SOCIAL_SERVER_ID") != "" {
			slog.Error("use one cluster project binding in cluster mode")
			os.Exit(1)
		}
		if os.Getenv("SOCIAL_GATEWAY_ORIGIN") != "" {
			binding = projectFile
		} else if err := authAdmin.BindK3sProject(context.Background(), projectFile); err != nil {
			slog.Error("cannot verify cluster project binding")
			os.Exit(1)
		}
	}
	if binding != "" && (os.Getenv("SOCIAL_GATEWAY_ORIGIN") == "" || os.Getenv("HA_SOCIAL_SERVER_ID") != "") {
		slog.Error("K3s social login requires a separate gateway origin and one exclusive project binding")
		os.Exit(1)
	}
	authAdmin.ProjectSocial = cfg.Mode == "standalone" && os.Getenv("SOCIAL_PROJECT_DOMAINS") == "1" && os.Getenv("SOCIAL_GATEWAY_ORIGIN") == ""
	if origin := strings.TrimSuffix(os.Getenv("SOCIAL_GATEWAY_ORIGIN"), "/"); origin != "" || authAdmin.ProjectSocial {
		u, err := url.Parse(origin)
		if !authAdmin.ProjectSocial && (err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || origin == strings.TrimSuffix(cfg.PublicOrigin, "/")) {
			slog.Error("SOCIAL_GATEWAY_ORIGIN must be a separate HTTPS origin")
			os.Exit(1)
		}
		authAdmin.SocialOrigin = origin
		endpoints := []string{"http://oauth-gateway:8081/health/ready"}
		if binding != "" {
			if err := authAdmin.BindK3sSocial(context.Background(), binding); err != nil {
				slog.Error("cannot verify K3s Auth project binding")
				os.Exit(1)
			}
			switch os.Getenv("K3S_SOCIAL_GATEWAYS") {
			case "1":
				authAdmin.K3sSingleGateway = true
			case "", "2":
				endpoints = append(endpoints, "http://oauth-gateway-b:8081/health/ready")
			default:
				slog.Error("K3S_SOCIAL_GATEWAYS must be 1 or 2")
				os.Exit(1)
			}
		} else if cfg.Mode == "cluster" {
			ha := authadmin.HAConnection{AdminIPs: os.Getenv("HA_SOCIAL_ADMIN_IPS"), ServerID: os.Getenv("HA_SOCIAL_SERVER_ID"), API: os.Getenv("HA_SOCIAL_API_ORIGIN"), Site: os.Getenv("HA_SOCIAL_SITE_ORIGIN"), Admin: os.Getenv("HA_SOCIAL_ADMIN_ORIGIN")}
			if ip := os.Getenv("HA_SOCIAL_LOGIN_IP"); ip != "" {
				ha.Egress = strings.TrimPrefix(origin, "https://") + ":" + ip
			}
			if !ha.Valid() || ha.Admin == origin || ha.API == origin || ha.Site == origin || ha.Admin == strings.TrimSuffix(cfg.PublicOrigin, "/") {
				slog.Error("cluster social login requires a server ID and distinct trusted HTTPS endpoints")
				os.Exit(1)
			}
			authAdmin.SocialHA = &ha
			endpoints = append(endpoints, "http://oauth-gateway-b:8081/health/ready")
		}
		ledger, err := socialstate.Configured(filepath.Join(filepath.Dir(cfg.DatabasePath), "social-grants.db"), cipher)
		if err != nil {
			slog.Error("cannot open social grant store")
			os.Exit(1)
		}
		defer ledger.Close()
		cleanupCtx, stopCleanup := context.WithCancel(context.Background())
		defer stopCleanup()
		go func() {
			tick := time.NewTicker(time.Minute)
			defer tick.Stop()
			for {
				select {
				case <-cleanupCtx.Done():
					return
				case <-tick.C:
					if ledger.Sweep(cleanupCtx) != nil {
						slog.Warn("social grant cleanup failed")
					}
				}
			}
		}()
		gateway = &http.Server{Handler: authAdmin.SocialBridge(ledger), ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
		probeClient := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		authAdmin.SocialReady = func(ctx context.Context) int {
			probes := make(chan bool, len(endpoints))
			for _, endpoint := range endpoints {
				go func() { probes <- social.Ready(ctx, probeClient, endpoint) }()
			}
			healthy := 0
			for range endpoints {
				if <-probes {
					healthy++
				}
			}
			return healthy
		}
	}
	options := httpapi.RouterOptions{
		ProjectInventory: os.Getenv("SBI_PROJECT_INVENTORY"),
		ClusterSocketDir: os.Getenv("CLUSTER_PROJECT_SOCKET_DIR"),
		ComputeSocket:    os.Getenv("ELASTIC_COMPUTE_SOCKET"),
		AliyunSocket:     os.Getenv("ALIYUN_SOCKET"), SSHDeploySocket: os.Getenv("SSH_DEPLOY_SOCKET"), ProjectServersSocket: os.Getenv("PROJECT_SERVERS_SOCKET"),
		ClusterAudit: database, ClusterReadOnly: os.Getenv("SBI_CLUSTER_READ_ONLY") == "1",
		ElasticSnapshot: os.Getenv("HA_ELASTIC_SNAPSHOT"),
		Backups:         backupManager,
		Nodes:           nodeService,
		HAReservations:  nativeStore,
		HACipher:        cipher,
		Auth:            httpapi.AuthOptions{Service: adminAuth, PublicOrigin: cfg.PublicOrigin, SecureCookies: cfg.SecureCookies},
		Projects:        httpapi.ProjectOptions{Projects: projects, AuthAdmin: authAdmin, Installer: installer, Inspector: provisionerClient, Lifecycle: lifecycleManager, ManagedTLS: provisionerClient, Preserved: held},
		HostResources:   provisionerClient,
		Operations:      operations,
		Configuration:   configurationManager,
		Functions:       functionManager,
	}
	if op := options.ProjectInventory; op != "" && (authAdmin.K3sID() != "ha.k3s-"+op ||
		cfg.Mode != "cluster" || os.Getenv("MANAGER_PROJECT_ONLY") != "1" ||
		options.ClusterSocketDir != "" || !filepath.IsAbs(options.ProjectServersSocket) || os.Getenv("SBI_UPGRADE_GATE") == "") {
		slog.Error("conflicting project Worker or unbound inventory")
		os.Exit(1)
	}
	if options.ProjectInventory != "" {
		options.ProjectLease, err = httpapi.ProjectReleaseLease(cfg.DatabasePath, os.Getenv("SBI_UPGRADE_GATE"))
		if err != nil {
			slog.Error("unverified project release gate")
			os.Exit(1)
		}
	}
	if endpoint, key := os.Getenv("SBI_ALERT_WEBHOOK"), os.Getenv("SBI_ALERT_SIGNING_KEY"); endpoint != "" || key != "" || options.ProjectServersSocket != "" && authAdmin.K3sID() != "" && authAdmin.K3sProject()["namespace"] != "docker" {
		options.ClusterNotifications = endpoint != "" || key != ""
		options.AlertHeartbeat = cfg.AlertHeartbeat
		run, e := httpapi.NewMonitor(options, endpoint, key)
		if e != nil {
			slog.Error("invalid cluster alert configuration")
			os.Exit(1)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var worker sync.WaitGroup
		worker.Go(func() { run(ctx) })
		defer func() { cancel(); worker.Wait() }()
	}
	api := httpapi.NewRouter(options)
	assets := webdist.Embedded()
	if cfg.WebDistPath != "" {
		assets = os.DirFS(cfg.WebDistPath)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	ready := func(ctx context.Context) bool {
		return provisionerReady(ctx, cfg.ProvisionerURL, provisionerHTTP)
	}
	enrolled := false
	if os.Getenv("MANAGER_PROJECT_ONLY") == "1" {
		project := authAdmin.K3sProject()
		path := os.Getenv("PROJECT_SERVERS_SOCKET")
		if cfg.Mode != "cluster" || project["id"] == "" || !filepath.IsAbs(path) {
			slog.Error("project-only Manager requires a bound cluster and project socket")
			os.Exit(1)
		}
		ready = func(ctx context.Context) bool { return projectReady(ctx, path, project) }
		// The root-owned marker exists only during an explicitly approved
		// switch. A broken inventory must not gate normal service restarts.
		if op := options.ProjectInventory; op != "" {
			if _, err := os.Lstat("/run/sbi-inventory-" + op + ".enrolling"); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				enrolled = httpapi.InventoryEnrollment(ctx, project, op)
				cancel()
			}
		}
	}
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, request *http.Request) {
		if err := database.DB().PingContext(request.Context()); err != nil || !ready(request.Context()) {
			http.Error(w, "dependencies unavailable", http.StatusServiceUnavailable)
			return
		}
		if enrolled {
			w.Header().Set("X-SBI-Inventory-Enrolled", "1")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/api/", api)
	mux.Handle("/", webdist.NewHandler(fs.FS(assets)))
	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	run(server, gateway)
}

func randomID() string {
	value := make([]byte, 18)
	if _, err := rand.Read(value); err != nil {
		panic("secure random source unavailable: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(value)
}

func projectReady(ctx context.Context, path string, project map[string]string) bool {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return false
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	msg := map[string]any{"project": project["name"], "namespace": project["namespace"], "cluster": project["cluster"], "id": project["id"], "request": map[string]string{"action": "status"}}
	if conn.SetDeadline(deadline) != nil || json.NewEncoder(conn).Encode(msg) != nil {
		return false
	}
	var reply struct {
		Cluster string
		Nodes   []json.RawMessage
		Control *httpapi.ProjectControl
	}
	pin := os.Getenv("SBI_PROJECT_CONTROL")
	return json.NewDecoder(io.LimitReader(conn, 256<<10)).Decode(&reply) == nil && reply.Cluster == project["cluster"] && len(reply.Nodes) > 0 &&
		(pin == "" || reply.Control.Matches(pin))
}

func provisionerReady(ctx context.Context, baseURL string, client *http.Client) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/health/live", nil)
	if err != nil {
		return false
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	return response.StatusCode == http.StatusNoContent
}

func run(server, gateway *http.Server) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if gateway != nil {
		var listener net.Listener
		var err error
		if addr := os.Getenv("SOCIAL_BRIDGE_ADDR"); addr != "" {
			listener, err = social.ListenRemote(addr, social.BridgeTLSDir)
		} else {
			listener, err = social.Listen(social.SocketPath)
		}
		if err != nil {
			slog.Error("social config listener failed", "error", err)
			os.Exit(1)
		}
		go func() {
			if err := gateway.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("social gateway failed", "error", err)
				os.Exit(1)
			}
		}()
		defer func() {
			timeout, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			_ = gateway.Shutdown(timeout)
		}()
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			slog.Error("manager shutdown failed", "error", err)
			_ = server.Close()
		}
	}()
	var err error
	if os.Getenv("MANAGER_FAILOVER") == "1" {
		listener, e := social.Listen(activeSocket)
		if e != nil {
			slog.Error("manager worker socket unavailable")
			os.Exit(1)
		}
		err = server.Serve(listener)
	} else if os.Getenv("MANAGER_RELOCATABLE") == "1" {
		err = server.ListenAndServeTLS("/run/manager-tls/server.crt", "/run/manager-tls/server.key")
	} else {
		err = server.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("manager server failed", "error", err)
		os.Exit(1)
	}
	<-drained
}
