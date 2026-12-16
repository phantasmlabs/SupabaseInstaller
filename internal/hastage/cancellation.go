package hastage

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

const markerFormat = "supabase-manager/ha-discard/v1"

var markerName = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{32}\.discarded$`)

type cancellation struct {
	Format        string    `json:"format"`
	NodeID        string    `json:"nodeId"`
	Generation    int64     `json:"generation"`
	ReservationID string    `json:"reservationId"`
	AttemptID     string    `json:"attemptId"`
	SHA256        string    `json:"sha256"`
	ExpiresAt     time.Time `json:"expiresAt"`
}

func cancellationProof(req contracts.HAStageRequest) []byte {
	p := req.Prepare
	data, _ := json.Marshal(cancellation{markerFormat, p.NodeID, p.Generation, p.ReservationID,
		req.AttemptID, req.SHA256, p.ExpiresAt.UTC()})
	return data
}

// Sweep only canonical, private cancellation records after a successful
// write. Keep the cost bounded and leave any interrupted discard that still
// has a matching configuration to the Manager's explicit cleanup retry.
func sweepExpired(dir int, nodeID, current string, now time.Time) {
	fd, err := unix.Openat(dir, ".", directoryFlags, 0)
	if err != nil {
		return
	}
	d := os.NewFile(uintptr(fd), ".")
	defer d.Close()
	names, _ := d.Readdirnames(128)
	removed := 0
	for _, name := range names {
		if name == current || !markerName.MatchString(name) {
			continue
		}
		raw, err := readFile(dir, name)
		var m cancellation
		if err != nil || len(raw) > 512 || json.Unmarshal(raw, &m) != nil || m.Format != markerFormat ||
			m.NodeID != nodeID || m.Generation < 1 || m.ReservationID+"-"+m.AttemptID+".discarded" != name ||
			!nodeidentity.ValidFingerprint(m.SHA256) || m.ExpiresAt.IsZero() || now.Before(m.ExpiresAt) {
			continue
		}
		canonical, err := json.Marshal(m)
		if err != nil || !bytes.Equal(raw, canonical) {
			continue
		}
		var st unix.Stat_t
		paired := strings.TrimSuffix(name, ".discarded") + ".json"
		if errors.Is(unix.Fstatat(dir, paired, &st, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT) && unix.Unlinkat(dir, name, 0) == nil {
			removed++
			if removed == 16 {
				break
			}
		}
	}
	if removed > 0 {
		_ = unix.Fsync(dir)
	}
}
