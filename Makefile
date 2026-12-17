GO_CACHE ?= /tmp/supabase-installer-go-cache

.PHONY: test test-go test-web test-node-routing test-database-backups test-local-recovery-points build lint integration verify-edge-event-worker verify-function-log-pipeline

test: test-go test-web

test-go:
	GOCACHE=$(GO_CACHE) go test ./...

test-web:
	npm test

.PHONY: test-isolated-recovery test-ha-lab test-replica-lab test-replica-peak test-replica-rollout test-session-lab test-session-failover test-lab-guards

test-isolated-recovery:
	GOCACHE=$(GO_CACHE) bash scripts/run-dr-acceptance.sh

test-lab-guards:
	GOCACHE=$(GO_CACHE) python3 -I -B -m unittest discover -s tests/ha
	python3 -I -B -m unittest discover -s tests/replicas

test-ha-lab:
	@test -n "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT path (docs/operations/ha-lab.md)" >&2; exit 2)
	GOCACHE=$(GO_CACHE) bash scripts/run-ha-acceptance.sh --cache "$(HA_CACHE)" --report "$(HA_REPORT)"

.PHONY: test-ha-staged-bootstrap test-ha-allocated-bootstrap test-ha-dcs-tls test-ha-reconnect test-ha-workspace
test-ha-staged-bootstrap:
	@test -n "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT path (docs/operations/ha-lab.md)" >&2; exit 2)
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/staged.py --cache "$(HA_CACHE)" --report "$(HA_REPORT)"

test-ha-allocated-bootstrap:
	@test -n "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT path (docs/operations/ha-lab.md)" >&2; exit 2)
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/staged.py --allocated --cache "$(HA_CACHE)" --report "$(HA_REPORT)"

test-ha-workspace:
	@test -n "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT path (docs/operations/ha-lab.md)" >&2; exit 2)
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/staged.py --allocated --workspace --cache "$(HA_CACHE)" --report "$(HA_REPORT)"

test-ha-dcs-tls:
	@test -n "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT path (docs/operations/ha-lab.md)" >&2; exit 2)
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/staged.py --allocated --dcs-tls --cache "$(HA_CACHE)" --report "$(HA_REPORT)"

test-ha-reconnect:
	@test -n "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT path (docs/operations/ha-lab.md)" >&2; exit 2)
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/staged.py --allocated --dcs-tls --compare-retries --cache "$(HA_CACHE)" --report "$(HA_REPORT)"

test-replica-lab:
	python3 -I -B scripts/run-replica-acceptance.py

test-replica-peak:
	python3 -I -B scripts/run-replica-acceptance.py --peak

test-replica-rollout:
	python3 -I -B scripts/run-replica-acceptance.py --rolling

test-session-lab:
	python3 -I -B scripts/run-replica-acceptance.py --sessions

test-session-failover:
	@test -n "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT path (docs/operations/replica-lab.md)" >&2; exit 2)
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/run-replica-acceptance.py --session-failover "$(HA_CACHE)" --report "$(HA_REPORT)"

build:
	GOCACHE=$(GO_CACHE) go build ./...
	npm run build

lint:
	GOCACHE=$(GO_CACHE) go vet ./...
	npm run lint

.PHONY: test-ha-stage-linux
test-ha-stage-linux:
	GOCACHE=$(GO_CACHE) bash scripts/test-ha-stage-linux.sh

.PHONY: test-ha-workloads
test-ha-workloads:
	python3 -I -B scripts/test-install-ha-workloads.py
	python3 -I -B scripts/test-ha-singleton.py
	python3 -I -B scripts/test-ha-realtime.py
	GOCACHE=$(GO_CACHE) go test ./internal/hapgprimary ./internal/haedge ./apps/haedge ./apps/manager/cmd/manager -run 'PrivateWriterAccess|Realtime|PrepareHAWorkload|Admission'

test-node-routing:
	bash scripts/test-install-supabase-node.sh
	python3 -B scripts/test-manage-supabase-nodes.py
	GOCACHE=$(GO_CACHE) go test -race -tags=integration -count=1 -run '^Test(RemoteProjectRouting|StageBootstrapFixture|AllocatedBootstrapFixture)$$' ./apps/manager/internal/httpapi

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

.PHONY: package-ha-region test-ha-delivery
package-ha-region:
	python3 -I -B scripts/package-ha-region.py --output "$$HA_PACKAGE"

test-ha-delivery:
	@set -eu; work=$$(mktemp -d); \
	trap 'rm -f "$$work/manager"; rmdir "$$work"' EXIT; \
	GOCACHE=$(GO_CACHE) go build -o "$$work/manager" ./apps/manager/cmd/manager; \
	export REGION_MANAGER_BIN="$$work/manager"; \
	for suite in install-ha-region package-ha-region check-ha-region install-ha-backup \
		migrate-ha-storage migrate-ha-postgres ha-migration-guard capture-local-point ha-object-history ha-isolated-apps ha-cutover ha-recovery-chain ha-site \
		ha-region ha-rebuild ha-guard ha-region-control ha-region-cluster \
		ha-region-election ha-region-apps ha-region-archive ha-region-report; do \
		echo "Testing $$suite"; python3 -I -B "scripts/test-$$suite.py"; \
	done

.PHONY: test-ha-seat-outage test-ha-partition-copy test-ha-tablespace-full
test-ha-seat-outage test-ha-partition-copy:
	@test -n "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT path" >&2; exit 2)
	GOCACHE=$(GO_CACHE) bash scripts/run-ha-acceptance.sh --cache "$(HA_CACHE)" --report "$(HA_REPORT)" $(if $(filter test-ha-seat-outage,$@),--seat-outage,--partition --standalone-copy)

test-ha-tablespace-full:
	bash scripts/test-ha-tablespace-full.sh

.PHONY: test-ha-witness-terms test-ha-local-faults
test-ha-witness-terms:
	GOCACHE=$(GO_CACHE) HA_CACHE="$(HA_CACHE)" bash scripts/test-ha-witness-terms.sh

# One engine and a fresh report directory. Heavy clusters run sequentially.
test-ha-local-faults:
	@test -d "$(HA_CACHE)" && test -n "$(HA_REPORT_DIR)" || (echo "Set HA_CACHE and a new HA_REPORT_DIR" >&2; exit 2)
	@mkdir -m 700 "$(HA_REPORT_DIR)"
	GOCACHE=$(GO_CACHE) bash scripts/run-ha-acceptance.sh --cache "$(HA_CACHE)" --check
	$(MAKE) test-ha-tablespace-full
	$(MAKE) test-ha-witness-terms
	$(MAKE) test-ha-joint-takeover
	$(MAKE) test-ha-linked-realtime HA_REPORT_DIR="$(HA_REPORT_DIR)/linked"
	$(MAKE) test-ha-whole-node HA_REPORT="$(HA_REPORT_DIR)/whole-node.json"
	$(MAKE) test-ha-invalid-witness HA_REPORT="$(HA_REPORT_DIR)/invalid-witness.json"
	GOCACHE=$(GO_CACHE) HA_ETCD_VACANCY_APK="$(HA_CACHE)/etcd-3.6.10-r1.apk" go test -tags=integration -count=1 -run '^TestEtcdVacancyDocker$$' ./internal/hapgprimary
	$(MAKE) test-ha-seat-outage HA_REPORT="$(HA_REPORT_DIR)/seat.json"
	$(MAKE) test-ha-partition-copy HA_REPORT="$(HA_REPORT_DIR)/partition.json"
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/run-replica-acceptance.py --session-failover "$(HA_CACHE)" --auto-realtime --report "$(HA_REPORT_DIR)/new.json"
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/run-replica-acceptance.py --session-failover "$(HA_CACHE)" --auto-realtime --existing-tenant --report "$(HA_REPORT_DIR)/existing.json"
	$(MAKE) test-ha-realtime-move HA_REPORT_DIR="$(HA_REPORT_DIR)/move"

.PHONY: test-ha-joint-takeover test-ha-realtime-move
test-ha-joint-takeover:
	@test -f "$(HA_CACHE)/etcd-3.6.10-r1.apk" || (echo "Set HA_CACHE to the verified arm64 HA cache" >&2; exit 2)
	@python3 -I -B -c 'import sys; sys.path.insert(0,"scripts/ha-lab"); from fixture import check_local_engine; check_local_engine()'
	GOCACHE=$(GO_CACHE) HA_ETCD_VACANCY_APK="$(HA_CACHE)/etcd-3.6.10-r1.apk" go test -tags=integration -count=1 -v -run '^TestJointTakeoverDocker$$' ./internal/hapgprimary

test-ha-realtime-move:
	@test -d "$(HA_CACHE)" && test -n "$(HA_REPORT_DIR)" || (echo "Set HA_CACHE and a new HA_REPORT_DIR" >&2; exit 2)
	@mkdir -m 700 "$(HA_REPORT_DIR)"
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/run-replica-acceptance.py --session-failover "$(HA_CACHE)" --move-realtime --report "$(HA_REPORT_DIR)/new.json"
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/run-replica-acceptance.py --session-failover "$(HA_CACHE)" --move-realtime --existing-tenant --report "$(HA_REPORT_DIR)/existing.json"

.PHONY: test-ha-linked-realtime
test-ha-linked-realtime:
	@test -d "$(HA_CACHE)" && test -n "$(HA_REPORT_DIR)" || (echo "Set HA_CACHE and a new HA_REPORT_DIR" >&2; exit 2)
	@mkdir -m 700 "$(HA_REPORT_DIR)"
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/joint_realtime.py --cache "$(HA_CACHE)" --fault lease --report "$(HA_REPORT_DIR)/lease.json"
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/joint_realtime.py --cache "$(HA_CACHE)" --fault crash --report "$(HA_REPORT_DIR)/crash.json"
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/joint_realtime.py --cache "$(HA_CACHE)" --fault partition --report "$(HA_REPORT_DIR)/partition.json"

.PHONY: test-ha-whole-node
test-ha-whole-node:
	@test -d "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT file" >&2; exit 2)
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/whole_node.py --cache "$(HA_CACHE)" --report "$(HA_REPORT)"

.PHONY: test-ha-invalid-witness
test-ha-invalid-witness:
	@test -d "$(HA_CACHE)" && test -n "$(HA_REPORT)" || (echo "Set HA_CACHE and a new HA_REPORT file" >&2; exit 2)
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/ha-lab/whole_node.py --cache "$(HA_CACHE)" --report "$(HA_REPORT)" --invalid-witness-first

.PHONY: test-v2-p8 verify-v2-p8
test-v2-p8:
	@test -n "$(P8_DIR)" && test -n "$(KEDA_MANIFEST)" || (echo "Set a new P8_DIR and KEDA_MANIFEST (docs/operations/p8-release.md)" >&2; exit 2)
	GOCACHE=$(GO_CACHE) python3 -I -B scripts/k3s/p8_release.py run --dir "$(P8_DIR)" --keda-manifest "$(KEDA_MANIFEST)" $(if $(KEDA_ARCHIVE),--keda-archive "$(KEDA_ARCHIVE)") $(if $(P8_BASELINE),--baseline "$(P8_BASELINE)")

verify-v2-p8:
	python3 -I -B scripts/k3s/p8_release.py verify --dir "$(or $(P8_DIR),docs/superpowers/specs)"
