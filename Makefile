GO_CACHE ?= /tmp/supabase-installer-go-cache

.PHONY: test test-go test-web test-node-routing test-database-backups test-local-recovery-points build lint integration verify-edge-event-worker verify-function-log-pipeline

test: test-go test-web

test-go:
	GOCACHE=$(GO_CACHE) go test ./...

test-web:
	npm test

.PHONY: test-isolated-recovery
test-isolated-recovery:
	GOCACHE=$(GO_CACHE) bash scripts/run-dr-acceptance.sh

build:
	GOCACHE=$(GO_CACHE) go build ./...
	npm run build

lint:
	GOCACHE=$(GO_CACHE) go vet ./...
	npm run lint

test-node-routing:
	bash scripts/test-install-supabase-node.sh
	python3 -B scripts/test-manage-supabase-nodes.py
	GOCACHE=$(GO_CACHE) go test -race -tags=integration -count=1 -run '^Test(RemoteProjectRouting)$$' ./apps/manager/internal/httpapi

test-database-backups:
	GOCACHE=$(GO_CACHE) go test -race ./internal/contracts ./apps/provisioner/cmd/provisioner ./apps/provisioner/internal/dbbackup ./apps/provisioner/internal/server ./apps/manager/internal/httpapi ./apps/manager/internal/provisioner -run 'Test(Backup|AuthenticatedFrames|PrivateBackups|WAL)'
	GOCACHE=$(GO_CACHE) SBI_TEST_BACKUP_IMAGE=supabase/postgres:17.6.1.136 go test -tags=integration -count=1 -run '^Test(DatabaseBackupDocker|WALDiskFullDocker)$$' -v ./apps/provisioner/internal/dbbackup
	GOCACHE=$(GO_CACHE) SBI_TEST_BACKUP_IMAGE=public.ecr.aws/supabase/postgres:17.6.1.156 go test -tags=integration -count=1 -run '^TestDatabaseBackupDocker$$' -v ./apps/provisioner/internal/dbbackup

test-local-recovery-points:
	GOCACHE=$(GO_CACHE) go test -race ./internal/contracts ./apps/provisioner/cmd/provisioner ./apps/provisioner/internal/dbbackup ./apps/provisioner/internal/server ./apps/manager/internal/httpapi ./apps/manager/internal/provisioner ./apps/manager/internal/store -run 'Test(LocalPoint|Backup|PrivateBackups)'
	GOCACHE=$(GO_CACHE) SBI_TEST_BACKUP_IMAGE=supabase/postgres:17.6.1.136 go test -tags=integration -count=1 -run '^Test(LocalPointDocker|PointStorageAdapterDocker)$$' -v ./apps/provisioner/internal/dbbackup
	GOCACHE=$(GO_CACHE) SBI_TEST_BACKUP_IMAGE=public.ecr.aws/supabase/postgres:17.6.1.156 go test -tags=integration -count=1 -run '^TestLocalPointDocker$$' -v ./apps/provisioner/internal/dbbackup

integration: test-node-routing
	GOCACHE=$(GO_CACHE) go test -tags=integration ./tests/integration/... -v

verify-edge-event-worker:
	./scripts/verify-edge-event-worker.sh

verify-function-log-pipeline:
	GOCACHE=$(GO_CACHE) python3 scripts/verify-function-log-pipeline.py
