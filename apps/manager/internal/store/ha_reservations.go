package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

var ErrHAConflict = errors.New("HA plan or reservation is no longer eligible")

var haID = regexp.MustCompile("^[0-9a-f]{32}$")

const haSampleLifetime = 45 * time.Second

type haClaimKey struct{}
type haClaim struct {
	id        string
	allocated bool
}

// WithHAReservation affects only a live preflight's port availability reads.
// All admissions still fence every lease, even if the incoming context is bound.
func WithHAReservation(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, haClaimKey{}, haClaim{id: id})
}

const reservationColumns = "id,plan_json,report_json,created_at_ns,expires_at_ns"

func scanHAReservation(row interface{ Scan(...any) error }) (contracts.HAReservation, error) {
	var r contracts.HAReservation
	var plan, report string
	var created, expires int64
	if err := row.Scan(&r.ID, &plan, &report, &created, &expires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return r, ErrNotFound
		}
		return r, err
	}
	r.CreatedAt = time.Unix(0, created).UTC()
	r.ExpiresAt = time.Unix(0, expires).UTC()
	if json.Unmarshal([]byte(plan), &r.Plan) != nil || json.Unmarshal([]byte(report), &r.Report) != nil || !validHAEvidence(r) {
		return contracts.HAReservation{}, ErrHAConflict
	}
	return r, nil
}

func readHAReservation(ctx context.Context, db rowQuerier, id string, now time.Time) (contracts.HAReservation, error) {
	return scanHAReservation(db.QueryRowContext(ctx, `SELECT `+reservationColumns+` FROM ha_claims WHERE id=? AND NOT allocated AND expires_at_ns>?`, id, now.UnixNano()))
}

func (s *Store) HAReservation(ctx context.Context, id string) (contracts.HAReservation, error) {
	return readHAReservation(ctx, s.db, id, time.Now())
}

func (s *Store) ListHAReservations(ctx context.Context) ([]contracts.HAReservation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+reservationColumns+` FROM ha_claims WHERE NOT allocated AND expires_at_ns>? ORDER BY created_at_ns DESC,id`, time.Now().UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []contracts.HAReservation{}
	for rows.Next() {
		r, err := scanHAReservation(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

func (s *Store) ReleaseHAReservation(ctx context.Context, id string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UnixNano()
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_stages s
 JOIN ha_claims r ON r.id=s.reservation_id
 WHERE s.reservation_id=? AND s.state<>'discarded' AND NOT r.allocated AND r.expires_at_ns>?)`, id, now).Scan(&active); err != nil {
			return err
		}
		if active {
			return ErrHAConflict
		}
		done, err := tx.ExecContext(ctx, `DELETE FROM ha_reservations WHERE id IN
 (SELECT id FROM ha_claims WHERE id=? AND NOT allocated AND expires_at_ns>?)`, id, now)
		if err != nil {
			return err
		}
		count, err := done.RowsAffected()
		if err == nil && count == 0 {
			return ErrNotFound
		}
		return err
	})
}

// Only the preflight service supplies reports. A fresh deployment has no
// migration source. It still requires the exact missing-source diagnostic.
func validHAEvidence(r contracts.HAReservation) bool {
	p, a := r.Plan, r.Report
	if !haID.MatchString(r.ID) || !validNodeTime(r.CreatedAt) || !validNodeTime(r.ExpiresAt) || r.ExpiresAt.Sub(r.CreatedAt) != contracts.HAPrepareTTL ||
		p.Mode != contracts.DeploymentModeHA || a.DeploymentAllowed || len(a.ReleaseBlockers) == 0 || len(a.Members) != 3 {
		return false
	}
	if p.SourceProjectID == "" && p.RecoveryPointID == "" {
		return a.Recovery == nil && len(a.Issues) == 1 && a.Issues[0].Code == "recovery_missing"
	}
	return contracts.ValidBackupID(p.SourceProjectID) && contracts.ValidBackupID(p.RecoveryPointID) && len(a.Issues) == 0 &&
		a.Recovery != nil && a.Recovery.BackupID == p.RecoveryPointID && a.Recovery.Revision > 0
}

func (s *Store) ReserveHA(ctx context.Context, r contracts.HAReservation) error {
	if !validHAEvidence(r) {
		return ErrHAConflict
	}
	plan, err := json.Marshal(r.Plan)
	if err != nil {
		return ErrHAConflict
	}
	report, err := json.Marshal(r.Report)
	if err != nil {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		if !r.ExpiresAt.After(now) {
			return ErrNotFound
		}
		if now.Before(r.CreatedAt) || now.Sub(r.CreatedAt) >= haSampleLifetime {
			return ErrHAConflict
		}
		// Expiry is effective on reads even without a cleanup worker. Reclaim
		// old keys in this same write transaction before checking uniqueness.
		if _, err := tx.ExecContext(ctx, `DELETE FROM ha_reservations WHERE id IN
 (SELECT id FROM ha_claims WHERE NOT allocated AND expires_at_ns<=?)`, now.UnixNano()); err != nil {
			return err
		}
		if err := checkHA(ctx, tx, r, haClaim{}, now); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO ha_reservations(id,plan_json,report_json,created_at_ns,expires_at_ns)
 SELECT ?,?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM ha_stages WHERE reservation_id=? AND state<>'discarded')
 AND NOT EXISTS(SELECT 1 FROM ha_allocations WHERE id=?)
 ON CONFLICT DO NOTHING`, r.ID, string(plan), string(report), r.CreatedAt.UnixNano(), r.ExpiresAt.UnixNano(), r.ID, r.ID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrHAConflict
		}
		b := r.Plan.Budget
		for i, m := range r.Plan.Members {
			if _, err = tx.ExecContext(ctx, `INSERT INTO ha_reserved_nodes(reservation_id,node_id,cores,memory_gib,disk_gib) VALUES(?,?,?,?,?)`, r.ID, m.NodeID, b.FreeCores, b.FreeMemoryGiB, b.FreeDiskGiB); err != nil {
				return err
			}
			for _, port := range r.Plan.MemberPorts(i) {
				if _, err = tx.ExecContext(ctx, `INSERT INTO ha_reserved_ports(reservation_id,node_id,port) VALUES(?,?,?)`, r.ID, m.NodeID, port); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// CheckHAReservation compares a fresh report to immutable original evidence.
// It cannot extend the lease or rebind a slot to a different host or build.
func (s *Store) CheckHAReservation(ctx context.Context, r contracts.HAReservation) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		_, err := checkHAReservationTx(ctx, tx, r)
		return err
	})
}

// Bind a new attempt to the original immutable evidence, after validating a
// new sample in the same write transaction as the attempt's insertion.
func checkHAReservationTx(ctx context.Context, tx *sql.Tx, r contracts.HAReservation) (contracts.HAReservation, error) {
	now := time.Now().UTC()
	old, err := readHAReservation(ctx, tx, r.ID, now)
	if err != nil {
		return old, err
	}
	if !sameHAEvidence(old, r) {
		return old, ErrHAConflict
	}
	if err = checkHA(ctx, tx, r, haClaim{id: r.ID}, now); err != nil {
		return old, err
	}
	if !r.ExpiresAt.After(time.Now()) {
		return old, ErrNotFound
	}
	return old, nil
}

func sameHAEvidence(old, r contracts.HAReservation) bool {
	if !validHAEvidence(r) || r.ID != old.ID || !r.CreatedAt.Equal(old.CreatedAt) || !r.ExpiresAt.Equal(old.ExpiresAt) ||
		!reflect.DeepEqual(r.Plan, old.Plan) || r.Report.CheckedAt.Before(old.Report.CheckedAt) {
		return false
	}
	for i, m := range r.Report.Members {
		prior := old.Report.Members[i]
		if m.AgentSHA256 != prior.AgentSHA256 || m.FailureDomain != prior.FailureDomain || !slices.Equal(m.Capabilities, prior.Capabilities) {
			return false
		}
	}
	return true
}

// Always check against Manager wall time after acquiring BEGIN IMMEDIATE.
// A caller cannot skip existing holds by supplying a different sample clock.
func checkHA(ctx context.Context, tx *sql.Tx, r contracts.HAReservation, own haClaim, now time.Time) error {
	p, a := r.Plan, r.Report
	if now.Before(a.CheckedAt) || now.Sub(a.CheckedAt) >= haSampleLifetime {
		return ErrHAConflict
	}
	if a.Recovery != nil {
		if err := checkHASource(ctx, tx, p, *a.Recovery); err != nil {
			return err
		}
	}
	b := p.Budget
	if len(p.Services) != 6 {
		return ErrHAConflict
	}
	domains := map[string]bool{}
	hosts := map[netip.Addr]bool{}
	for i, seat := range p.Members {
		m := a.Members[i]
		ports := p.MemberPorts(i)
		req := contracts.HAPrepareRequest{
			ReservationID: r.ID, NodeID: m.ID, Generation: m.Generation, Seat: string(rune('A' + i)),
			AgentSHA256: m.AgentSHA256, ExpiresAt: r.ExpiresAt, Ports: ports, Services: map[string]int{},
			FreeCores: b.FreeCores, FreeMemoryGiB: b.FreeMemoryGiB, FreeDiskGiB: b.FreeDiskGiB,
		}
		for _, service := range p.Services {
			req.Services[service.Name] = service.Replicas[i]
		}
		// A permanent allocation has no lease deadline. Check its original
		// request shape without granting a new temporary lease.
		admittedAt := now
		if own.allocated {
			admittedAt = r.CreatedAt
		}
		if !req.ValidAt(admittedAt) || !m.Usable || !m.Online || m.State != "active" || m.ID != seat.NodeID || m.Generation != seat.Generation ||
			m.AgentSHA256 != a.Members[0].AgentSHA256 || domains[m.FailureDomain] ||
			m.CapabilityVersion < 2 || (seat.HTTP && p.Ingress.TLS == "managed" && m.CapabilityVersion < 3) ||
			!slices.Equal(m.Capabilities, nodeidentity.Capabilities(m.CapabilityVersion)) {
			return ErrHAConflict
		}
		n, err := scanNode(tx.QueryRowContext(ctx, `SELECT `+nodeSummary+` FROM managed_nodes WHERE id=?`, m.ID), false)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNodeUnavailable) {
			return ErrHAConflict
		}
		if err != nil {
			return err
		}
		addr, err := nodeidentity.PrivateAddress(n.Address)
		if err != nil || hosts[addr.Addr()] || n.State != "active" || n.Generation != seat.Generation || n.FailureDomain != m.FailureDomain ||
			now.Before(n.LastSeen) || now.Sub(n.LastSeen) >= haSampleLifetime || !slices.Equal(n.Capabilities, m.Capabilities) {
			return ErrHAConflict
		}
		hosts[addr.Addr()] = true
		domains[n.FailureDomain] = true
		if err := checkHAResources(ctx, tx, m, b, own, now); err != nil {
			return err
		}
		if len(ports) != len(m.FreePorts) {
			return ErrHAConflict
		}
		for _, port := range ports {
			if !slices.Contains(m.FreePorts, port) {
				return ErrHAConflict
			}
			used, err := portInUse(ctx, tx, m.ID, port, own, now)
			if err != nil {
				return err
			}
			if used {
				return ErrHAConflict
			}
			if own.id != "" {
				var owned bool
				if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_reserved_ports WHERE reservation_id=? AND node_id=? AND port=?)`, own.id, m.ID, port).Scan(&owned); err != nil {
					return err
				}
				if !owned {
					return ErrHAConflict
				}
			}
		}
	}
	return nil
}

func checkHAResources(ctx context.Context, tx *sql.Tx, m contracts.HAMemberCheck, b contracts.HABudget, own haClaim, now time.Time) error {
	host := m.Resources
	if host == nil || now.Sub(host.CollectedAt) < -5*time.Second || now.Sub(host.CollectedAt) >= haSampleLifetime ||
		host.CPUCores < 1 || math.IsNaN(host.CPUPercent) || host.CPUPercent < 0 || host.CPUPercent > 100 ||
		host.MemoryUsedBytes > host.MemoryTotalBytes || host.DiskUsedBytes > host.DiskTotalBytes {
		return ErrHAConflict
	}
	var cores, memory, disk int64
	var owns bool
	err := tx.QueryRowContext(ctx, `WITH claims AS (
 SELECT n.*, (n.reservation_id=? AND r.allocated=?) AS own
 FROM ha_reserved_nodes n JOIN ha_claims r ON r.id=n.reservation_id
 WHERE n.node_id=? AND (r.allocated OR r.expires_at_ns>?)
 ) SELECT COALESCE(SUM(cores) FILTER(WHERE NOT own),0),
 COALESCE(SUM(memory_gib) FILTER(WHERE NOT own),0),
 COALESCE(SUM(disk_gib) FILTER(WHERE NOT own),0),
 count(*) FILTER(WHERE own AND cores=? AND memory_gib=? AND disk_gib=?)>0 FROM claims`,
		own.id, own.allocated, m.ID, now.UnixNano(), b.FreeCores, b.FreeMemoryGiB, b.FreeDiskGiB).Scan(&cores, &memory, &disk, &owns)
	if err != nil {
		return err
	}
	if (own.id != "" && !owns) ||
		float64(host.CPUCores)*(100-host.CPUPercent) < (float64(cores)+float64(b.FreeCores))*100 ||
		(host.MemoryTotalBytes-host.MemoryUsedBytes)>>30 < uint64(memory)+uint64(b.FreeMemoryGiB) ||
		(host.DiskTotalBytes-host.DiskUsedBytes)>>30 < uint64(disk)+uint64(b.FreeDiskGiB) {
		return ErrHAConflict
	}
	return nil
}

func checkHASource(ctx context.Context, tx *sql.Tx, p contracts.HAPreflightPlan, proof contracts.HARecoveryCheck) error {
	req := contracts.DatabaseBackupRequest{BackupID: p.RecoveryPointID, ProjectID: p.SourceProjectID, Revision: proof.Revision, Scope: contracts.BackupScopeLocal}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT p.slug,b.coordinate_storage,b.manifest_json FROM projects p
 JOIN project_deployments d ON d.project_id=p.id AND d.mode='standalone' AND d.generation=1
 JOIN database_backups b ON b.project_id=p.id AND b.slug=p.slug AND b.revision=p.config_revision AND b.scope='local'
 JOIN operations o ON o.id=b.operation_id AND o.project_id=p.id AND o.type='BACKUP' AND o.status='SUCCEEDED'
 WHERE p.id=? AND p.config_revision=? AND p.config_revision=p.last_good_revision AND p.status='RUNNING'
 AND json_extract(p.services_json,'$.database')=1 AND b.operation_id=? AND b.manifest_json IS NOT NULL
 AND EXISTS (
   SELECT 1 FROM operation_targets t LEFT JOIN managed_nodes n ON n.id=t.node_id AND n.generation=t.node_generation
   WHERE t.operation_id=b.operation_id AND t.project_id=p.id AND t.slug=p.slug AND t.node_id=d.node_id
   AND t.mode=d.mode AND t.generation=d.generation
   AND ((d.node_id='local' AND t.node_generation=0) OR (d.node_id<>'local'
     AND n.state='active' AND n.capability_version>=2 AND n.last_seen_ns BETWEEN ? AND ?))
 )`, req.ProjectID, proof.Revision, proof.BackupID, time.Now().Add(-haSampleLifetime).UnixNano(), time.Now().UnixNano()).Scan(&req.Slug, &req.CoordinateStorage, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrHAConflict
	}
	if err != nil {
		return err
	}
	var b contracts.DatabaseBackup
	if json.Unmarshal([]byte(raw), &b) != nil || b.Validate(req) != nil || b.ImageID != proof.ImageID || b.PostgresVersion != proof.PostgresVersion ||
		b.TemplateSHA256 != proof.TemplateSHA256 || !b.CreatedAt.Equal(proof.CreatedAt) {
		return ErrHAConflict
	}
	return nil
}
