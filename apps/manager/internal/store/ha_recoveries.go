package store

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

const recoveryLifetime = 120 * time.Second
const recoveryLimit = 9007199254740991
const recoveryDomain = "SBI-HA-RECOVERY-V1\n"

var recoveryName = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")
var recoveryHash = regexp.MustCompile("^[a-f0-9]{64}$")
var recoveryAttempt = regexp.MustCompile("^[a-f0-9]{32}$")
var ErrRecoveryProof = errors.New("unverified recovery report")

type HARecoveryIdentity struct {
	ProjectID  string `json:"projectId"`
	SystemID   string `json:"systemId"`
	Attempt    string `json:"attempt"`
	Manifest   string `json:"manifestSHA256"`
	Controller string `json:"controller"`
	Witness    string `json:"witness"`
	Term       string `json:"term"`
}

type HARecoveryRegistration struct {
	HARecoveryIdentity
	PublicKey string `json:"publicKey"`
}

type HARecoveryReport struct {
	HARecoveryIdentity
	Sequence   int64    `json:"sequence"`
	State      string   `json:"state"`
	ObservedAt string   `json:"observedAt"`
	Primary    string   `json:"primary"`
	Standbys   []string `json:"standbys"`
}

type HARecovery struct {
	HARecoveryReport
	Revision int64 `json:"revision"`
}

func (i HARecoveryIdentity) valid() bool {
	return recoveryName.MatchString(i.ProjectID) && contracts.ValidPGSystemID(i.SystemID) &&
		recoveryAttempt.MatchString(i.Attempt) && recoveryHash.MatchString(i.Manifest) &&
		recoveryName.MatchString(i.Controller) && recoveryName.MatchString(i.Witness) &&
		i.Controller != i.Witness && contracts.ValidPGSystemID(i.Term)
}

func (r HARecoveryRegistration) Valid() bool {
	return r.HARecoveryIdentity.valid() && recoveryHash.MatchString(r.PublicKey) &&
		r.PublicKey != strings.Repeat("0", 64) && r.PublicKey != "01"+strings.Repeat("0", 62)
}

func (r HARecoveryReport) valid(now time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, r.ObservedAt)
	if err != nil || !r.HARecoveryIdentity.valid() || r.Sequence <= 0 || r.Sequence > recoveryLimit ||
		at.Before(now.Add(-recoveryLifetime)) || at.After(now.Add(15*time.Second)) || r.Standbys == nil {
		return false
	}
	// Mirror the controller's signed topology contract. A never rejoins a
	// promoted cluster in this recovery attempt.
	switch r.State {
	case "healthy":
		return r.Primary == "A" && slices.Equal(r.Standbys, []string{"B", "C"})
	case "degraded":
		return (r.Primary == "B" && slices.Equal(r.Standbys, []string{"C"})) ||
			(r.Primary == "C" && slices.Equal(r.Standbys, []string{"B"}))
	case "fenced":
		return r.Primary == "" && len(r.Standbys) == 0
	default:
		return false
	}
}

const recoverySelect = `SELECT project_id,system_id,attempt,manifest_sha256,controller,witness,term,revision,sequence,observed_at,state,primary_seat,standby_seats,public_key FROM ha_recoveries`

type recoveryRow struct {
	HARecovery
	key ed25519.PublicKey
}

func scanRecovery(row interface{ Scan(...any) error }) (recoveryRow, error) {
	var r recoveryRow
	var seats string
	var key []byte
	err := row.Scan(&r.ProjectID, &r.SystemID, &r.Attempt, &r.Manifest, &r.Controller, &r.Witness, &r.Term, &r.Revision, &r.Sequence, &r.ObservedAt, &r.State, &r.Primary, &seats, &key)
	r.Standbys = strings.Split(seats, "")
	if len(key) != ed25519.PublicKeySize && err == nil {
		return r, ErrHAConflict
	}
	r.key = key
	return r, err
}

func (r recoveryRow) public(now time.Time) HARecovery {
	if r.State == "fenced" || r.State == "retired" {
		r.Primary = ""
		r.Standbys = []string{}
	} else if r.State == "healthy" || r.State == "degraded" {
		at, err := time.Parse(time.RFC3339Nano, r.ObservedAt)
		if err != nil || at.Before(now.Add(-recoveryLifetime)) || at.After(now.Add(15*time.Second)) {
			r.State = "stale"
		}
	}
	return r.HARecovery
}

func (s *Store) ListHARecoveries(ctx context.Context) ([]HARecovery, error) {
	rows, err := s.db.QueryContext(ctx, recoverySelect+" ORDER BY project_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HARecovery{}
	now := time.Now()
	for rows.Next() {
		r, err := scanRecovery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r.public(now))
	}
	return out, rows.Err()
}

func (s *Store) EnrollHARecovery(ctx context.Context, req HARecoveryRegistration) (HARecovery, error) {
	if !req.Valid() {
		return HARecovery{}, ErrHAConflict
	}
	key, _ := hex.DecodeString(req.PublicKey)
	var revision int64
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		var used bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_retired_recovery_attempts WHERE attempt=? UNION ALL SELECT 1 FROM ha_recoveries WHERE attempt=?)`, req.Attempt, req.Attempt).Scan(&used); err != nil {
			return err
		}
		if used {
			return ErrHAConflict
		}
		return tx.QueryRowContext(ctx, `INSERT INTO ha_recoveries(project_id,system_id,attempt,manifest_sha256,controller,witness,term,public_key,revision)
        VALUES(?,?,?,?,?,?,?,?,1)
        ON CONFLICT(project_id) DO UPDATE SET system_id=excluded.system_id,attempt=excluded.attempt,manifest_sha256=excluded.manifest_sha256,
        controller=excluded.controller,witness=excluded.witness,term=excluded.term,public_key=excluded.public_key,
        revision=revision+1,sequence=0,observed_at='',state='pending',primary_seat='',standby_seats=''
        WHERE state='retired' RETURNING revision`, req.ProjectID, req.SystemID, req.Attempt, req.Manifest, req.Controller, req.Witness, req.Term, key).Scan(&revision)
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrHAConflict
	}
	return HARecovery{HARecoveryReport: HARecoveryReport{HARecoveryIdentity: req.HARecoveryIdentity, State: "pending", Standbys: []string{}}, Revision: revision}, err
}

func (s *Store) RetireHARecovery(ctx context.Context, project string, revision int64) (HARecovery, error) {
	var r recoveryRow
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		r, err = scanRecovery(tx.QueryRowContext(ctx, recoverySelect+" WHERE project_id=? AND revision=? AND state!='retired'", project, revision))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrHAConflict
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO ha_retired_recovery_attempts(attempt) VALUES(?)", r.Attempt); err != nil {
			return err
		}
		r.State = "retired"
		r.Revision++
		return haChanged(tx.ExecContext(ctx, "UPDATE ha_recoveries SET state='retired',revision=revision+1 WHERE project_id=? AND revision=?", project, revision))
	})
	return r.public(time.Now()), err
}

// Reports are observations from a registered controller. They never grant write
// authority, trigger failover or confer native Agent privileges.
func (s *Store) ReportHARecovery(ctx context.Context, project string, raw, signature []byte) (HARecovery, error) {
	var report HARecoveryReport
	if json.Unmarshal(raw, &report, json.RejectUnknownMembers(true)) != nil ||
		report.ProjectID != project || !report.valid(time.Now()) {
		return HARecovery{}, ErrRecoveryProof
	}
	before, err := scanRecovery(s.db.QueryRowContext(ctx, recoverySelect+" WHERE project_id=?", project))
	if errors.Is(err, sql.ErrNoRows) {
		return HARecovery{}, ErrRecoveryProof
	}
	if err != nil {
		return HARecovery{}, err
	}
	if before.HARecoveryIdentity != report.HARecoveryIdentity || before.State == "retired" ||
		!ed25519.Verify(before.key, append([]byte(recoveryDomain), raw...), signature) {
		return HARecovery{}, ErrRecoveryProof
	}
	at, _ := time.Parse(time.RFC3339Nano, report.ObservedAt)
	previous, _ := time.Parse(time.RFC3339Nano, before.ObservedAt)
	if report.Sequence <= before.Sequence || at.Before(previous) {
		return HARecovery{}, ErrHAConflict
	}
	// A loss of fencing proof hides the writer, but must not erase promotion
	// history. An already-promoted recovery cannot revert or promote again.
	if report.State == "fenced" {
		report.Primary = before.Primary
		report.Standbys = before.Standbys
	} else {
		if before.Primary != "" && before.Primary != report.Primary &&
			(before.Primary != "A" || !slices.Contains(before.Standbys, report.Primary)) {
			return HARecovery{}, ErrHAConflict
		}
	}
	// Guard against concurrent reports, retirement and re-enrollment after the
	// signature check without taking a write transaction for unauthenticated input.
	err = haChanged(s.db.ExecContext(ctx, `UPDATE ha_recoveries
        SET sequence=?,observed_at=?,state=?,primary_seat=?,standby_seats=?,revision=revision+1
        WHERE project_id=? AND attempt=? AND revision=? AND state!='retired'`,
		report.Sequence, report.ObservedAt, report.State, report.Primary, strings.Join(report.Standbys, ""),
		project, report.Attempt, before.Revision))
	if err != nil {
		return HARecovery{}, err
	}
	before.HARecoveryReport = report
	before.Revision++
	return before.public(time.Now()), nil
}
