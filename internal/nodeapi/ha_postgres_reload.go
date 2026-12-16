package nodeapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hatruststore"
)

const HAPostgresReloadPath = HATrustRotationPath + "/postgres"

// The wire request can only select a transition pre-authorized on this node.
// No runtime location, command, connection parameters or keys cross the wire.
type PostgresReloadRequest struct {
	Joint bool                             `json:"joint,omitempty"`
	Pair  contracts.HATrustRotationRequest `json:"pair"`
	From  hatruststore.ReloadPhase         `json:"from"`
	To    hatruststore.ReloadPhase         `json:"to"`
}

func HAPostgresReloadReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("postgres-reload", challenge, capabilities, body)
}

func postgresReloadEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string) {
	var q PostgresReloadRequest
	if jsonv2.Unmarshal(body, &q, jsonv2.RejectUnknownMembers(true)) != nil || q.Pair.Action != "check" || !q.Pair.ValidAt(time.Now()) || q.Pair.Current.NodeID != id || q.Pair.Current.Generation != generation {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	canonical, err := json.Marshal(q)
	if err != nil || !bytes.Equal(canonical, body) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	dir := os.Getenv("NODE_HA_PG_RELOAD_DIR")
	if dir == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithDeadline(ctx, q.Pair.Current.ExpiresAt)
	defer cancel()
	err = dispatchPostgresReload(ctx, dir, root, q, body)
	if errors.Is(err, hatruststore.ErrPostgresUnconfirmed) || errors.Is(err, hatruststore.ErrEtcdUnconfirmed) || ctx.Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusConflict)
		return
	}
	w.Header().Set(HAReceiptHeader, HAPostgresReloadReceipt(challenge, capabilities, body))
	w.WriteHeader(http.StatusNoContent)
}

var errReloadPin = errors.New("local PostgreSQL reload authorization unavailable")

// The operator provisions an exclusive runtime with data/ and tls/ under
// a private directory. Serialize requests across authorization replacements.
func dispatchPostgresReload(ctx context.Context, dir, root string, q PostgresReloadRequest, body []byte) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return errReloadPin
	}
	base, err := haagentfs.OpenRoot(dir)
	if err != nil {
		return errReloadPin
	}
	defer unix.Close(base)
	var st unix.Stat_t
	if unix.Fstat(base, &st) != nil || st.Mode&07777 != 0700 || int(st.Uid) != os.Geteuid() || haagentfs.Lock(ctx, base) != nil {
		return errReloadPin
	}
	data, err := haagentfs.PrivateDir(base, "data", false)
	if err != nil {
		return errReloadPin
	}
	defer unix.Close(data)
	var cfg struct {
		Joint    *jointReload   `json:"joint,omitempty"`
		SHA256   string         `json:"sha256"`
		Endpoint netip.AddrPort `json:"endpoint"`
	}
	raw, err := haagentfs.ReadFile(base, "reload.json", 2048)
	if err != nil || jsonv2.Unmarshal(raw, &cfg, jsonv2.RejectUnknownMembers(true)) != nil || q.Joint != (cfg.Joint != nil) || cfg.SHA256 != fmt.Sprintf("%x", sha256.Sum256(body)) || !cfg.Endpoint.Addr().IsLoopback() || cfg.Endpoint.Addr().Zone() != "" || cfg.Endpoint.Port() == 0 {
		return errReloadPin
	}
	db := filepath.Join(dir, "data")
	pid, err := haagentfs.ReadFile(data, "postmaster.pid", 4096)
	lines := strings.Split(string(pid), "\n")
	if err != nil || len(lines) < 4 || lines[1] != db || lines[3] != strconv.Itoa(int(cfg.Endpoint.Port())) {
		return errReloadPin
	}
	valid := func() bool {
		live, err := haagentfs.ReadFile(data, "postmaster.pid", 4096)
		return err == nil && bytes.Equal(pid, live) && haagentfs.SameDir(base, data, "data")
	}
	pg := hatruststore.PostgresRuntime{Dir: dir, Endpoint: cfg.Endpoint, Signal: func(ctx context.Context) error {
		if !valid() {
			return errReloadPin
		}
		return exec.CommandContext(ctx, "pg_ctl", "-D", db, "reload").Run()
	}}
	seat := hatruststore.PostgresSeat{Root: root, Pair: q.Pair, Runtime: pg}
	if cfg.Joint != nil {
		err = cfg.Joint.apply(ctx, seat, q, func() bool {
			check, e := haagentfs.ReadFile(base, "reload.json", 2048)
			return e == nil && bytes.Equal(raw, check) && valid()
		})
	} else {
		err = seat.ReloadStep(ctx, q.From, q.To)
	}
	if err != nil {
		return err
	}
	check, err := haagentfs.ReadFile(base, "reload.json", 2048)
	if err != nil || !bytes.Equal(raw, check) || !valid() {
		return hatruststore.ErrPostgresUnconfirmed
	}
	return nil
}
