package main

import (
	"bufio"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	pool "supabase-manager/apps/provisioner/internal/hapooler"
	"supabase-manager/internal/haagentfs"
)

func (o *owner) handle(ctx context.Context, g *pool.TCPIngress, action string) ([]byte, error) {
	move := pool.Move{TenantID: o.TenantID, From: o.From, To: o.To}
	for _, r := range o.Replicas {
		move.Replicas = append(move.Replicas, r.Name)
	}
	switch action {
	case "status":
		open, clients, err := g.Status()
		if err != nil {
			return nil, err
		}
		rows, err := o.Observe(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"open": open, "ingressClients": clients, "replicas": rows})
	case "drain", "stop":
		return nil, g.Fence(ctx, o, action == "stop")
	case "open-source":
		return nil, g.RestoreVerified(ctx, o, o.From)
	case "open-target":
		return nil, g.RestoreVerified(ctx, o, o.To)
	case "rollback", "resume-rollback":
		move.From, move.To = move.To, move.From
	case "move", "resume":
	default:
		return nil, invalid
	}
	if strings.HasPrefix(action, "resume") {
		return nil, g.Resume(ctx, move, o)
	}
	return nil, g.Run(ctx, move, o)
}
func serve(ctx context.Context, dir string, fd int) error {
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return invalid
	}
	raw, err := haagentfs.ReadFile(fd, "pool.json", 65536)
	var cfg config
	if err != nil || jsonv2.Unmarshal(raw, &cfg, jsonv2.RejectUnknownMembers(true)) != nil {
		return invalid
	}
	routes, err := cfg.routes()
	if err != nil {
		return err
	}
	gate, err := pool.NewTCPIngress(cfg.TenantID, routes)
	if err != nil {
		return err
	}
	defer gate.Close()
	if runtime.GOOS == "linux" {
		// One process per tenant in the host namespace, even if someone
		// accidentally starts a second copy with another config directory.
		lock, e := net.ListenUnix("unix", &net.UnixAddr{Name: "@supabase-ha-pool-" + cfg.TenantID, Net: "unix"})
		if e != nil {
			return invalid
		}
		defer lock.Close()
	}
	o := owner{config: cfg, run: execute, lease: func() bool {
		var a, b unix.Stat_t
		return unix.Fstat(fd, &a) == nil && unix.Lstat(dir, &b) == nil && a.Ino == b.Ino && a.Dev == b.Dev && int(b.Uid) == os.Geteuid() && b.Mode&07777 == 0700
	}}
	path := filepath.Join(dir, "control.sock")
	if st, e := os.Lstat(path); e == nil {
		if st.Mode()&os.ModeSocket == 0 || !o.lease() || os.Remove(path) != nil {
			return invalid
		}
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return invalid
	}
	defer ln.Close()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	for ctx.Err() == nil {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return invalid
		}
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		request, err := bufio.NewReaderSize(conn, 64).ReadSlice('\n')
		if err == nil {
			call, cancel := context.WithTimeout(ctx, 5*time.Minute)
			out, e := o.handle(call, gate, strings.TrimSpace(string(request)))
			cancel()
			conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if e != nil {
				fmt.Fprintln(conn, "error", e)
			} else if len(out) > 0 {
				fmt.Fprintln(conn, string(out))
			} else {
				fmt.Fprintln(conn, "ok")
			}
		}
		conn.Close()
	}
	return nil
}
func run(ctx context.Context, dir, action string) error {
	fd, err := haagentfs.OpenRoot(dir)
	if err != nil {
		return invalid
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || int(st.Uid) != os.Geteuid() || st.Mode&07777 != 0700 {
		return invalid
	}
	if action == "serve" {
		return serve(ctx, dir, fd)
	}
	conn, err := net.DialTimeout("unix", filepath.Join(dir, "control.sock"), 5*time.Second)
	if err != nil {
		return invalid
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(310 * time.Second))
	if _, err = fmt.Fprintln(conn, action); err != nil {
		return invalid
	}
	line, err := bufio.NewReaderSize(conn, 65536).ReadSlice('\n')
	if err != nil {
		return invalid
	}
	fmt.Print(string(line))
	if string(line) != "ok\n" && !json.Valid(line) {
		return invalid
	}
	return nil
}
func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "ha-pooler /absolute/private-directory serve|status|drain|stop|open-source|open-target|move|resume|rollback|resume-rollback")
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if e := run(ctx, os.Args[1], os.Args[2]); e != nil {
		fmt.Fprintln(os.Stderr, "Pool operation unconfirmed. Check status before retrying.")
		os.Exit(1)
	}
}
