// Private upstream. Run on the project's isolated Docker network only.
package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"supabase-manager/internal/haedge"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "-ready" {
		client := http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Get("http://127.0.0.1:8080/readyz")
		if err != nil {
			os.Exit(1)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return
	}
	id, seats, dir := os.Getenv("HA_EDGE_SERVER"), os.Getenv("HA_EDGE_SEATS"), os.Getenv("HA_EDGE_DIR")
	// Lock the dedicated state directory before reading the persisted hold.
	lock, err := os.Open(dir)
	if err != nil {
		log.Fatal(err)
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		log.Fatal(err)
	}
	policy := admissionPath(dir, id)
	limits, err := admissionSnapshot(policy, true, os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	e, err := haedge.NewWithLimits(dir, id, seats, limits)
	if err != nil {
		log.Fatal(err)
	}
	if err = e.ConfigureWriterGates(os.Getenv("HA_EDGE_WRITER_GATES"), os.Getenv("HA_EDGE_PG_CA_DER")); err != nil {
		log.Fatal("invalid HA Edge writer gate enrollment")
	}
	if err = e.ConfigureRealtime(os.Getenv("HA_EDGE_REALTIME_ANON_KEY")); err != nil {
		log.Fatal("invalid Realtime anonymous token or missing writer gates")
	}
	if err = e.ConfigureReadCache(os.Getenv("HA_EDGE_CACHE_RELATION")); err != nil {
		log.Fatal("invalid HA Edge read cache relation")
	}
	switch os.Getenv("HA_EDGE_COMMERCE") {
	case "", "off":
	case "on":
		if e.EnableCommerce() != nil {
			log.Fatal("commerce requires sbi_products cache")
		}
	default:
		log.Fatal("invalid HA_EDGE_COMMERCE")
	}
	switch os.Getenv("HA_EDGE_AFFINITY") {
	case "", "off":
	case "on":
		if e.EnableAffinity() != nil {
			log.Fatal("affinity requires commerce")
		}
	case "balanced":
		if e.EnableBalancedAffinity() != nil {
			log.Fatal("balanced affinity requires commerce")
		}
	default:
		log.Fatal("invalid HA_EDGE_AFFINITY")
	}
	watchAdmission(policy, e)
	e.StartHealth(context.Background())
	socket := filepath.Join(dir, id+".sock")
	// A crash can leave the previous socket inode behind. The lock excludes
	// a live owner. Never remove any other type of file.
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err = os.Remove(socket); err != nil {
			log.Fatal(err)
		}
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		log.Fatal(err)
	}
	defer ln.Close()
	if err = os.Chmod(socket, 0600); err != nil {
		log.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				log.Fatal(err)
			}
			go e.ServeControl(c)
		}
	}()
	srv := http.Server{Addr: ":8080", Handler: e, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
