//go:build integration

package hatruststore

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestEtcdReloadDocker(t *testing.T) {
	apk := os.Getenv("HA_ETCD_RELOAD_APK")
	if apk == "" {
		t.Skip("requires cached etcd 3.6.10 APK")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	raw, err := os.ReadFile(apk)
	must(t, err)
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != "c2ebed4370960ed7f687d6b7a08dacfd65c69472a0e943cd32793e96115b7650" {
		t.Fatal("wrong APK")
	}
	extract := exec.CommandContext(ctx, "tar", "-xOf", "-", "usr/bin/etcd")
	extract.Stdin = bytes.NewReader(raw)
	etcd, err := extract.Output()
	must(t, err)
	binary := filepath.Join(t.TempDir(), "reload.test")
	build := exec.CommandContext(ctx, "go", "test", "-tags=integration", "-c", "-o", binary, ".")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	child, err := os.ReadFile(binary)
	must(t, err)
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	for name, data := range map[string][]byte{"etcd": etcd, "reload.test": child} {
		must(t, w.WriteHeader(&tar.Header{Name: name, Mode: 0700, Size: int64(len(data))}))
		_, err = w.Write(data)
		must(t, err)
	}
	must(t, w.Close())
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none", "--read-only", "--tmpfs", "/tmp:exec,mode=1777", "--add-host", "dcs-b:127.0.0.1", "--user", "postgres", "-i", "--entrypoint", "/bin/sh", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", "cd /tmp; tar xf -; HA_ETCD_RELOAD_CHILD=1 ./reload.test -test.run='^TestEtcdReloadChild$' -test.timeout=90s -test.v")
	cmd.Stdin = &archive
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}

func TestEtcdReloadChild(t *testing.T) {
	if os.Getenv("HA_ETCD_RELOAD_CHILD") != "1" {
		t.Skip("isolated container only")
	}
	root, q, e := etcdFixture(t)
	c, p := "https://127.0.0.1:2379", "https://127.0.0.1:2380"
	dir := e.Dir + "/tls/"
	args := []string{"--name=dcs-b", "--data-dir=" + e.Dir + "/data", "--initial-cluster=dcs-b=" + p, "--listen-peer-urls=" + p, "--initial-advertise-peer-urls=" + p, "--listen-client-urls=" + c, "--advertise-client-urls=https://dcs-b:2379", "--client-cert-auth=true", "--peer-client-cert-auth=true", "--cert-file=" + dir + "server.crt", "--key-file=" + dir + "server.key", "--trusted-ca-file=" + dir + "client-ca.crt", "--client-cert-file=" + dir + "gateway.crt", "--client-key-file=" + dir + "gateway.key", "--peer-cert-file=" + dir + "peer.crt", "--peer-key-file=" + dir + "peer.key", "--peer-trusted-ca-file=" + dir + "peer-ca.crt"}
	var proc *exec.Cmd
	log := e.Dir + "/log"
	e.Start = func(context.Context) error {
		f, err := os.Create(log)
		if err != nil {
			return err
		}
		defer f.Close()
		proc = exec.Command("/tmp/etcd", args...)
		proc.Stderr = f
		proc.Stdout = f
		return proc.Start()
	}
	e.Stop = func(ctx context.Context) error {
		if proc == nil {
			return nil
		}
		if err := proc.Process.Signal(syscall.SIGTERM); err != nil {
			return err
		}
		err := proc.Wait()
		if status, ok := proc.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGTERM {
			err = nil
		}
		proc = nil
		return err
	}
	ctx := t.Context()
	must(t, e.Start(ctx))
	defer e.Stop(ctx)
	defer func() {
		if t.Failed() {
			b, _ := os.ReadFile(log)
			t.Log(string(b[max(0, len(b)-2700):]))
		}
	}()
	get := func(raw []byte, field string) uint64 {
		m := regexp.MustCompile(`"` + field + `":"([a-f0-9]+)"`).FindSubmatch(raw)
		if len(m) != 2 {
			return 0
		}
		n, _ := strconv.ParseUint(string(m[1]), 16, 64)
		return n
	}
	for until := time.Now().Add(6 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		b, _ := os.ReadFile(log)
		e.Cluster, e.Member = get(b, "cluster-id"), get(b, "local-member-id")
		if e.Cluster != 0 && e.Member != 0 && bytes.Contains(b, []byte("serving client traffic securely")) {
			break
		}
		if time.Now().After(until) {
			t.Fatal("no member", e.Cluster, e.Member)
		}
	}
	move := func(from, to ReloadPhase) error { return ReloadEtcd(ctx, root, q, from, to, e) }
	e.PeersReady = func(context.Context) error { return errors.New("quorum unavailable") }
	if move(CurrentOnly, CurrentOverlap) == nil {
		t.Fatal("missing votes")
	}
	e.PeersReady = func(context.Context) error { return nil }
	must(t, move(CurrentOnly, CurrentOverlap))
	must(t, move(CurrentOnly, CurrentOverlap))
	start := e.Start
	calls := 0
	e.Start = func(c context.Context) error {
		calls++
		if calls == 1 {
			return errors.New("start failed")
		}
		return start(c)
	}
	if move(CurrentOverlap, NextOverlap) != errUnavailable || calls != 2 {
		t.Fatal("rollback", calls)
	}
	e.Start = start
	must(t, move(CurrentOverlap, NextOverlap))
	must(t, move(NextOverlap, NextOnly))
	must(t, move(NextOnly, NextOverlap))
	must(t, move(NextOverlap, CurrentOverlap))
	must(t, move(CurrentOverlap, CurrentOnly))
}
