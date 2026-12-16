package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const activeSocket = "/run/manager-ha/active.sock"

// The kernel releases ownership on process exit, including SIGKILL. The file
// must remain on the same local volume for the entire life of both workers.
func acquireWorker(ctx context.Context, database string, standby bool) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(database), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(database+".worker.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !standby || !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Byte forwarding preserves HTTP upgrades, streaming and upload limits. Never
// replay a partially delivered request when a worker disappears.
func forwardManager(c net.Conn) {
	defer c.Close()
	worker, err := net.DialTimeout("unix", activeSocket, time.Second)
	if err != nil {
		return
	}
	defer worker.Close()
	go func() { io.Copy(worker, c); worker.(*net.UnixConn).CloseWrite() }()
	io.Copy(c, worker)
}

func serveFront() error {
	ln, err := net.Listen("tcp", ":8080")
	if err != nil {
		return err
	}
	defer ln.Close()
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go forwardManager(c)
	}
}

func probeWorker() bool {
	client := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", activeSocket)
	}}}
	res, err := client.Get("http://localhost/health/ready")
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == 204
}
