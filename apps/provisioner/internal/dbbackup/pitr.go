package dbbackup

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// A target is never interpolated as supplied by the caller. PostgreSQL has
// microsecond precision; reject an ambiguous offset or discarded precision.
type RecoveryTarget struct {
	Time string `json:"time,omitempty"`
	LSN  string `json:"lsn,omitempty"`
}

var targetTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

func (target RecoveryTarget) arguments(c walChain) ([]string, error) {
	if (target.Time == "") == (target.LSN == "") || c.Segments == 0 {
		return nil, errInvalid
	}
	kind, arg := "time", ""
	if target.Time != "" {
		t, err := time.Parse(time.RFC3339Nano, target.Time)
		if err != nil || !targetTime.MatchString(target.Time) || t.UTC().Year() < 1 || t.UTC().Year() > 9999 {
			return nil, errInvalid
		}
		arg = t.UTC().Format("2006-01-02 15:04:05.000000-07:00")
	} else {
		n, err := lsnValue(target.LSN)
		lower, _ := lsnValue(c.StartLSN)
		upper, _ := lsnValue(c.EndLSN)
		if err != nil || n < lower || n >= upper {
			return nil, errInvalid
		}
		kind, arg = "lsn", formatLSN(n)
	}
	return []string{"pitr", kind, arg, strconv.FormatUint(uint64(c.Timeline), 10)}, nil
}

type WALVerification struct {
	Backup         contracts.DatabaseBackup `json:"backup"`
	Segments       uint64                   `json:"segments"`
	ArchivedEndLSN string                   `json:"archivedEndLsn"`
	Target         *RecoveryTarget          `json:"target,omitempty"`
	Replay         *ReplayEvidence          `json:"replay,omitempty"`
}

// PostgreSQL reports a replay position at a record boundary. It need not
// equal the requested LSN. A record may not have a transaction timestamp.
type ReplayEvidence struct {
	ReplayLSN         string     `json:"replayLsn"`
	RecoveryTimeline  uint32     `json:"recoveryTimeline"`
	LastTransactionAt *time.Time `json:"lastTransactionAt,omitempty"`
}

func (p *ReplayEvidence) parse(output string, b contracts.DatabaseBackup) error {
	var result ReplayEvidence
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, "SBI_PITR|") {
			continue
		}
		fields := strings.Split(line, "|")
		if len(fields) != 4 || result.ReplayLSN != "" {
			return ErrVerification
		}
		position, err := lsnValue(fields[1])
		baseEnd, baseErr := lsnValue(b.EndLSN)
		timeline, timelineErr := strconv.ParseUint(fields[2], 10, 32)
		if err != nil || baseErr != nil || position < baseEnd || timelineErr != nil || uint32(timeline) <= b.Timeline {
			return ErrVerification
		}
		result.ReplayLSN, result.RecoveryTimeline = formatLSN(position), uint32(timeline)
		if fields[3] != "" {
			micros, err := strconv.ParseInt(fields[3], 10, 64)
			ts := time.UnixMicro(micros).UTC()
			if err != nil || ts.Year() < 1 || ts.Year() > 9999 {
				return ErrVerification
			}
			result.LastTransactionAt = &ts
		}
	}
	if result.ReplayLSN == "" {
		return ErrVerification
	}
	*p = result
	return nil
}

// VerifyWAL accepts an independently copied backup directory. It never consults
// an active collector, live project, Manager, source container or a node token.
func (r *Repository) VerifyWAL(ctx context.Context, id string, target *RecoveryTarget) (WALVerification, error) {
	var empty WALVerification
	var proof *ReplayEvidence
	b, err := r.backup(id)
	if err != nil {
		return empty, err
	}
	c, err := r.readChain(b)
	if err != nil || c.Segments == 0 {
		return empty, ErrWALGap
	}
	if target == nil {
		if r.verify(ctx, filepath.Join(r.root, id), b, false) != nil {
			return empty, ErrVerification
		}
		if err = r.walkWAL(ctx, b, c, nil); err != nil {
			return empty, err
		}
	} else {
		args, err := target.arguments(c)
		if err != nil {
			return empty, err
		}
		proof = &ReplayEvidence{}
		err = r.recoveryInput(ctx, b, c, func(input io.Reader) error {
			return runVerifier(ctx, b, input, proof, nil, args...)
		})
		if err != nil {
			return empty, err
		}
		if target.Time != "" && proof.LastTransactionAt != nil {
			t, _ := time.Parse(time.RFC3339Nano, target.Time)
			if proof.LastTransactionAt.After(t) {
				return empty, ErrVerification
			}
		}
	}
	return WALVerification{Backup: b, Segments: c.Segments, ArchivedEndLSN: c.EndLSN, Target: target, Replay: proof}, nil
}

// Stream directly into the private ephemeral container. A corrupt or incomplete
// chain never gets the final sentinel required to start PostgreSQL.
func (r *Repository) recoveryInput(ctx context.Context, b contracts.DatabaseBackup, c walChain, consume func(io.Reader) error) error {
	pr, pw := io.Pipe()
	finished := make(chan error, 1)
	go func() {
		// Supabase images ship BusyBox tar. Combine entries into one
		// portable archive rather than relying on concatenated-tar flags.
		tw := tar.NewWriter(pw)
		err := r.consumeBase(filepath.Join(r.root, b.BackupID), b, func(src io.Reader) error {
			tr := tar.NewReader(src)
			for {
				h, err := tr.Next()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return errInvalid
				}
				if err = tw.WriteHeader(h); err != nil {
					return err
				}
				if _, err = io.Copy(tw, tr); err != nil {
					return err
				}
			}
		})
		if err == nil {
			err = r.walkWAL(ctx, b, c, tw)
		}
		_ = pw.CloseWithError(err)
		finished <- err
	}()
	err := consume(pr)
	_ = pr.Close()
	writeErr := <-finished
	if writeErr != nil && !errors.Is(writeErr, io.ErrClosedPipe) {
		return writeErr
	}
	return errors.Join(err, writeErr)
}

func (r *Repository) walkWAL(ctx context.Context, b contracts.DatabaseBackup, head walChain, tw *tar.Writer) error {
	c := newChain(b)
	for c.Segments < head.Segments {
		if err := ctx.Err(); err != nil {
			return err
		}
		var target io.Writer = io.Discard
		if tw != nil {
			if err := tw.WriteHeader(&tar.Header{Name: "wal/" + c.name(b), Size: segmentSize, Mode: 0600}); err != nil {
				return err
			}
			target = tw
		}
		tip, err := r.readWAL(b, c, target)
		if err != nil {
			return err
		}
		c.Segments++
		c.TipSHA256 = tip
	}
	if c.TipSHA256 != head.TipSHA256 {
		return ErrWALGap
	}
	if tw == nil {
		return nil
	}
	if err := tw.WriteHeader(&tar.Header{Name: "wal/complete", Mode: 0600}); err != nil {
		return err
	}
	return tw.Close()
}
