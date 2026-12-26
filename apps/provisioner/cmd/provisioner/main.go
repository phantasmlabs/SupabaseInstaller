package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
	provisionerconfig "supabase-manager/apps/provisioner/internal/config"
	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/apps/provisioner/internal/nodeagent"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/proxy"
	provisionerruntime "supabase-manager/apps/provisioner/internal/runtime"
	provisionerserver "supabase-manager/apps/provisioner/internal/server"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "inspect-upgrade" || os.Args[1] == "capture-installer-r2") {
		if inspectInstaller(os.Args[1] == "capture-installer-r2") != nil {
			slog.Error("existing runtime, function or PostgreSQL identity check failed")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "backup-ha-seat" || os.Args[1] == "restore-ha-seat") {
		if seatSnapshot(os.Args[1:], os.Stdin, os.Stdout) != nil {
			slog.Error("HA seat snapshot unavailable or invalid")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "verify-next-term" {
		if err := nodeagent.VerifyNextTerm(os.Stdin); err != nil {
			slog.Error("next term verification failed")
			os.Exit(1)
		}
		fmt.Println("ha-next-term-v1-ready")
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "prepare-next-controller" {
		if err := nodeagent.PrepareNextController(os.Stdin, os.Stdout); err != nil {
			slog.Error("next controller enrollment unavailable")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "prepare-next-term" {
		if err := nodeagent.PrepareNextTerm(os.Stdin, os.Stdout); err != nil {
			slog.Error("next term enrollment unavailable")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "prepare-writer-confirmation" {
		if err := nodeagent.PrepareWriterConfirmation(context.Background(), os.Stdout); err != nil {
			slog.Error("writer recovery unconfirmed")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "restore-database" || os.Args[1] == "restore-point" || os.Args[1] == "recovery-db" || os.Args[1] == "export-backup" || os.Args[1] == "compare-objects" || os.Args[1] == "sync-project" || os.Args[1] == "sync-backup" || os.Args[1] == "prune-backup" || os.Args[1] == "review-retention") {
		if err := offlineRecovery(os.Args[1], os.Args[2:]); err != nil {
			slog.Error("offline backup operation failed", "command", os.Args[1], "reason", recoveryError(err))
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "drill-history" {
		if err := drillReport(os.Args[2:], os.Stdout); err != nil {
			slog.Error("drill history unavailable or invalid")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "check-live-objects" {
		if err := checkLiveObjects(os.Args[2:]); err != nil {
			slog.Error("local objects unavailable, changed or inconsistent")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "archive-wal" {
		if err := archiveWAL(os.Args[2:]); err != nil {
			slog.Error("WAL archive operation failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "prepare-backup" {
		if err := prepareBackup(os.Args[2:]); err != nil {
			slog.Error("database backup preparation failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "verify-backup" {
		if err := verifyBackup(os.Args[2:]); err != nil {
			slog.Error("database backup verification failed")
			os.Exit(1)
		}
		return
	}
	switch os.Getenv("PROVISIONER_MODE") {
	case "node":
		var err error
		if action := os.Getenv("NODE_ACTION"); action == "serve" || action == "check" {
			var server *http.Server
			var closeRoot func()
			server, closeRoot, err = nodeagent.Server()
			if err == nil && action == "check" && os.Getenv("NODE_HA_TAKEOVER_DIR") != "" {
				_, err = os.Stdout.WriteString("ha-takeover-v1-ready\n")
			}
			if err == nil && action == "check" && os.Getenv("NODE_HA_CONFIRM_WRITER") == "1" && os.Getenv("NODE_HA_WRITER_INGRESS") == "1" {
				_, err = os.Stdout.WriteString("ha-confirm-writer-v1-ready\n")
			}
			if err == nil && action == "check" && os.Getenv("NODE_HA_WRITER_GATES") != "" {
				_, err = os.Stdout.WriteString("ha-writer-gates-v1-ready\n")
			}
			if err == nil && action == "check" && os.Getenv("NODE_HA_SINGLETON_GATES") != "" {
				_, err = os.Stdout.WriteString("ha-singleton-gates-v1-ready\n")
			}
			if err == nil && action == "check" && os.Getenv("NODE_HA_S3_GATE") != "" {
				_, err = os.Stdout.WriteString("ha-s3-gate-v1-ready\n")
			}
			if err == nil && action == "check" && os.Getenv("NODE_RUNTIME") == "enabled" && os.Getenv("DATABASE_BACKUP_ROOT") != "" {
				_, err = os.Stdout.WriteString("node-backup-v1-ready\n")
			}
			if err == nil && action == "serve" {
				err = run(server)
			}
			if closeRoot != nil {
				closeRoot()
			}
		} else {
			err = nodeagent.Setup(context.Background(), os.Stdin, os.Stdout)
		}
		if err != nil {
			slog.Error("node agent failed", "error", err)
			os.Exit(1)
		}
		return
	case collectorMode:
		if err := runCollectorProcess(); err != nil {
			slog.Error("function log collector failed", "error", err)
			os.Exit(1)
		}
		return
	case "":
	default:
		slog.Error("invalid PROVISIONER_MODE")
		os.Exit(1)
	}
	cfg, err := provisionerconfig.Load()
	if err != nil {
		slog.Error("invalid provisioner configuration", "error", err)
		os.Exit(1)
	}
	openRoot := projectfs.New
	policy := os.Getenv("SBI_PRESERVED_STOPPED")
	if policy != "" && (os.Getenv("SBI_PRESERVE_PROJECTS") != "1" || os.Getenv("DATABASE_BACKUP_ROOT") != "") {
		slog.Error("preservation requires an existing Installer root without WAL workers")
		os.Exit(1)
	}
	switch os.Getenv("SBI_PRESERVE_PROJECTS") {
	case "1":
		openRoot = func(base string) (*projectfs.Root, error) { return projectfs.OpenPreserving(base, policy) }
	case "", "0":
	default:
		slog.Error("invalid SBI_PRESERVE_PROJECTS")
		os.Exit(1)
	}
	root, err := openRoot(cfg.ProjectRoot)
	if err != nil {
		slog.Error("initialize project root", "error", err)
		os.Exit(1)
	}
	defer root.Close()
	dockerSource, err := health.NewDockerSource(cfg.DockerHost)
	if err != nil {
		slog.Error("initialize Docker client", "error", err)
		os.Exit(1)
	}
	proxyClient := proxy.Client(proxy.DisabledClient{})
	certificateStager := proxy.CertificateStager(proxy.DisabledClient{})
	if cfg.NginxProxyMode == "managed" {
		managedProxy := proxy.NewManagedClient(cfg.NginxProxySocket, cfg.NginxProxyToken)
		proxyClient = managedProxy
		certificateStager = managedProxy
	}
	backend := provisionerruntime.NewBackend(root, compose.NewRunner(compose.OSExecutor{}), health.NewInspector(dockerSource), proxyClient)
	backend.SetProvisionerImageRef(cfg.ProvisionerImageRef)
	backend.SetUseUpstreamResources(cfg.UseUpstreamResources)
	if cfg.AcceptanceInspectorFailOnce {
		backend.EnableAcceptanceInspectorFailure()
	}
	repository, err := backupRepository()
	if err != nil {
		slog.Error("invalid database backup repository or key, backups disabled")
	}
	if repository != nil {
		bg, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); repository.RunWAL(bg, cfg.ProjectRoot) }()
		defer func() { stop(); <-done }()
	}
	handler := provisionerserver.New(provisionerserver.Options{ManagerToken: cfg.ManagerToken, ProjectFS: root, Backend: backend, CertificateStager: certificateStager, Backups: repository})
	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	if err := run(server); err != nil {
		slog.Error("provisioner server failed", "error", err)
		os.Exit(1)
	}
}

func run(server *http.Server) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() {
		if server.TLSConfig != nil {
			done <- nodeagent.ListenAndServe(server)
		} else {
			done <- server.ListenAndServe()
		}
	}()
	// Serve returns as soon as the listener closes. Wait for active handlers
	// before the caller closes the project root.
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return err
		}
		err = <-done
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
