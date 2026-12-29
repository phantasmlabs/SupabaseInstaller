package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	managerconfig "supabase-manager/apps/manager/internal/config"
)

// This is a wrong-volume/key guard, not a lease. Only an external cluster
// controller with confirmed fencing may mount this local block filesystem.
func checkVolume(cfg managerconfig.Config, seal bool) error {
	id := os.Getenv("MANAGER_VOLUME_ID")
	b, err := hex.DecodeString(id)
	invalid := errors.New("invalid or unavailable Manager volume")
	if err != nil || len(b) != 16 || cfg.Mode != "cluster" || os.Getenv("MANAGER_FAILOVER") == "1" {
		return invalid
	}
	info, err := os.Lstat(cfg.DatabasePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return invalid
	}
	mode := "ro"
	if seal {
		mode = "rw"
	}
	db, err := catalog(cfg.DatabasePath, mode)
	if err != nil {
		return invalid
	}
	defer db.Close()
	var valid bool
	if db.QueryRow("SELECT EXISTS(SELECT 1 FROM admins) AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='region_recovery_isolation')").Scan(&valid) != nil || !valid {
		return invalid
	}
	mac := hmac.New(sha256.New, cfg.MasterEncryptionKey)
	mac.Write([]byte("sbi-manager-volume-v1:" + id))
	expected := mac.Sum(nil)
	if seal {
		tx, e := db.Begin()
		if e != nil {
			return invalid
		}
		defer tx.Rollback()
		if _, e = tx.Exec("CREATE TABLE manager_volume_identity (singleton INTEGER PRIMARY KEY CHECK(singleton=1), proof BLOB NOT NULL) STRICT"); e != nil {
			return invalid
		}
		if _, e = tx.Exec("INSERT INTO manager_volume_identity VALUES(1,?)", expected); e != nil {
			return invalid
		}
		return tx.Commit()
	}
	var proof []byte
	if db.QueryRow("SELECT proof FROM manager_volume_identity WHERE singleton=1").Scan(&proof) != nil || !hmac.Equal(proof, expected) {
		return invalid
	}
	return nil
}

func relocationTargets(raw string) ([]string, error) {
	pair := strings.Split(raw, ",")
	invalid := errors.New("two distinct private Manager addresses required")
	if len(pair) != 2 || pair[0] == pair[1] {
		return nil, invalid
	}
	for _, s := range pair {
		ip, err := netip.ParseAddr(s)
		if err != nil || !ip.Is4() || !ip.IsPrivate() {
			return nil, invalid
		}
	}
	return pair, nil
}

// End-to-end TLS, including the health checks. Never replay application
// bytes, even when a backend disappears halfway through a write.
func forwardTLS(client net.Conn, targets []string) {
	defer client.Close()
	for _, target := range targets {
		upstream, err := net.DialTimeout("tcp", net.JoinHostPort(target, "8443"), time.Second)
		if err != nil {
			continue
		}
		defer upstream.Close()
		go func() { io.Copy(upstream, client); upstream.(*net.TCPConn).CloseWrite() }()
		io.Copy(client, upstream)
		return
	}
}

func servePair() error {
	targets, err := relocationTargets(os.Getenv("MANAGER_BACKENDS"))
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", ":8443")
	if err != nil {
		return err
	}
	defer ln.Close()
	slots := make(chan struct{}, 1024)
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
			go func() { defer func() { <-slots }(); forwardTLS(c, targets) }()
		default:
			c.Close()
		}
	}
}

func sealVolume(cfg managerconfig.Config) error {
	lock, err := acquireWorker(context.Background(), cfg.DatabasePath, false)
	if err != nil {
		return err
	}
	defer lock.Close()
	return checkVolume(cfg, true)
}

// Health probes connect locally while checking the same hostname and trust
// chain used by the remote client. Do not follow redirects or use HTTP_PROXY.
func probePair(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host {
		return false
	}
	t := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:8443")
	}}
	client := http.Client{Transport: t, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get(origin + "/health/ready")
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == 204
}
