package hapgprimary

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

//go:embed upgrade_apps.py
var passwordHelpers string

//go:embed password.py
var passwordBody string

var errPassword = errors.New("HA database rotation not confirmed; retain the maintenance lock and retry the same operation")

type passwordSeat struct {
	Peer       string `json:"peer"`
	Identity   string `json:"identity"`
	KnownHosts string `json:"knownHosts"`
	ID         string `json:"containerId"`
	Image      string `json:"image"`
	Label      string `json:"ownerLabel"`
}

type passwordConfig struct {
	Scope   string                  `json:"scope"`
	Leader  string                  `json:"leader"`
	Cluster string                  `json:"etcdClusterId"`
	Seats   map[string]passwordSeat `json:"seats"`
}

func privatePasswordPath(path string, key bool) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\r\n\t %") {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return false
	}
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 ||
		(int(st.Uid) != os.Geteuid() && st.Uid != 0) || st.Mode&0022 != 0 || (key && st.Mode&0077 != 0) {
		return false
	}
	for p := filepath.Dir(path); p != "/"; p = filepath.Dir(p) {
		if unix.Lstat(p, &st) != nil || (int(st.Uid) != os.Geteuid() && st.Uid != 0) || (st.Mode&0022 != 0 && !(st.Uid == 0 && st.Mode&unix.S_ISVTX != 0)) {
			return false
		}
	}
	return true
}

func (cfg passwordConfig) valid() bool {
	if !regexp.MustCompile(`^sbi-ha-[a-f0-9]{32}$`).MatchString(cfg.Scope) || len(cfg.Seats) != 3 {
		return false
	}
	n, err := strconv.ParseUint(cfg.Cluster, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != cfg.Cluster {
		return false
	}
	seen := map[string]bool{}
	for _, k := range []string{"A", "B", "C"} {
		s := cfg.Seats[k]
		if !regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,30}@[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`).MatchString(s.Peer) ||
			!privatePasswordPath(s.Identity, true) || !privatePasswordPath(s.KnownHosts, false) ||
			!dockerID.MatchString(s.ID) || !digest.MatchString(s.Image) || !dockerID.MatchString(s.Label) ||
			seen[s.Peer] || seen[s.ID] {
			return false
		}
		seen[s.Peer], seen[s.ID] = true, true
	}
	_, ok := cfg.Seats[cfg.Leader]
	return ok
}

func passwordSSH(ctx context.Context, s passwordSeat, remote string, input []byte) ([]byte, error) {
	child, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	cmd := exec.CommandContext(child, "/usr/bin/ssh", "-F", "/dev/null", "-T", "-i", s.Identity,
		"-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "ClearAllForwardings=yes", "-o", "ConnectTimeout=6", "-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "UserKnownHostsFile="+s.KnownHosts, s.Peer, remote)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	cmd.Stdin = bytes.NewReader(input)
	return cmd.Output()
}

type passwordProbe struct {
	Term    string `json:"term"`
	Changed bool   `json:"changed"`
}

func (cfg passwordConfig) execute(ctx context.Context, seat, phase, term, system, manifest, previous, desired string) (passwordProbe, error) {
	s := cfg.Seats[seat]
	alias := "pg-" + strings.ToLower(seat)
	tag := standbyOwner
	if seat == "A" {
		tag = owner
	}
	inspect := `/usr/bin/docker container inspect --format '{{.Id}} {{.Name}} {{.Image}} {{.State.Running}} {{.State.Paused}} {{index .Config.Labels "` + tag + `"}}' ` + s.ID
	data, err := passwordSSH(ctx, s, inspect, nil)
	if err != nil || strings.TrimSpace(string(data)) != strings.Join([]string{s.ID, "/" + cfg.Scope + "-" + alias, s.Image, "true", "false", s.Label}, " ") {
		return passwordProbe{}, errPassword
	}
	script := restScript + "\n" + quorumBody + "\n" + passwordHelpers + "\n" + passwordBody + "\n"
	input, _ := json.Marshal([]string{previous, desired, term})
	request := append([]byte(script), input...)
	defer clear(input)
	defer clear(request)
	remote := fmt.Sprintf(`/usr/bin/docker container exec -i -u postgres %s python3 -I -B -c 'import sys;exec(sys.stdin.buffer.read(%d))' %s %s %s %s %s pg-%s %s`, s.ID, len(script), system, alias, cfg.Scope, manifest, phase, strings.ToLower(cfg.Leader), cfg.Cluster)
	data, err = passwordSSH(ctx, s, remote, request)
	var result passwordProbe
	if err != nil || len(data) > 256 || json.Unmarshal(data, &result) != nil ||
		!regexp.MustCompile(`^[1-9][0-9]{0,19}:-?[1-9][0-9]{0,19}$`).MatchString(result.Term) || (term != "" && term != result.Term) {
		return passwordProbe{}, errPassword
	}
	return result, nil
}

type passwordCommand func(context.Context, string, string, string, string, string, string, string) (passwordProbe, error)

func (cfg passwordConfig) rotate(ctx context.Context, system, manifest, previous, desired string, run passwordCommand) error {
	seats := []string{"A", "B", "C"}
	term := ""
	round := func(phase string) bool {
		var results [3]passwordProbe
		var failed [3]error
		var wg sync.WaitGroup
		for i, seat := range seats {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], failed[i] = run(ctx, seat, phase, term, system, manifest, previous, desired)
			}()
		}
		wg.Wait()
		for i, r := range results {
			if failed[i] != nil || r.Term == "" || r.Term != results[0].Term || (term != "" && r.Term != term) || phase == "verify" && !r.Changed {
				return false
			}
		}
		term = results[0].Term
		return true
	}
	if !round("inspect") {
		return errPassword
	}
	if result, err := run(ctx, cfg.Leader, "commit", term, system, manifest, previous, desired); err != nil || result.Term != term || !result.Changed {
		return errPassword
	}
	if !round("reload") || !round("verify") {
		return errPassword
	}
	return nil
}

// RotateDatabasePassword requires exclusive maintenance on a drained three-seat cluster.
// An error never implies the SQL transaction was rolled back. Retry with the same pair.
func RotateDatabasePassword(ctx context.Context, configPath, systemID, manifestSHA256, previous, desired, expectedScope string) error {
	pw := regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	system, err := strconv.ParseUint(systemID, 10, 64)
	if err != nil || system == 0 || strconv.FormatUint(system, 10) != systemID || !dockerID.MatchString(manifestSHA256) ||
		!pw.MatchString(previous) || !pw.MatchString(desired) || previous == desired {
		return errPassword
	}
	cfg, err := readPasswordConfig(configPath, expectedScope)
	if err != nil {
		return err
	}
	return cfg.rotate(ctx, systemID, manifestSHA256, previous, desired, cfg.execute)
}

// ValidatePasswordConfig checks the local pins without contacting a member.
func ValidatePasswordConfig(path, scope string) error {
	_, err := readPasswordConfig(path, scope)
	return err
}

func readPasswordConfig(configPath, expectedScope string) (passwordConfig, error) {
	if !privatePasswordPath(configPath, true) {
		return passwordConfig{}, errPassword
	}
	f, err := os.Open(configPath)
	if err != nil {
		return passwordConfig{}, errPassword
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() > 65536 {
		return passwordConfig{}, errPassword
	}
	dec := json.NewDecoder(io.LimitReader(f, 65537))
	dec.DisallowUnknownFields()
	var cfg passwordConfig
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF || !cfg.valid() || cfg.Scope != expectedScope {
		return passwordConfig{}, errPassword
	}
	return cfg, nil
}
