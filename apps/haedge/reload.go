package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"supabase-manager/internal/haedge"
)

// Read a complete snapshot. Project caps, slot, probe configuration and
// signing identity always come from the original deployment.
func admissionSnapshot(path string, startup bool, get func(string) string) (haedge.Limits, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if startup && errors.Is(err, os.ErrNotExist) {
		return edgeLimits(get)
	}
	if err != nil {
		return haedge.Limits{}, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return haedge.Limits{}, fmt.Errorf("unsafe admission file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	var v struct {
		Inflight *int `json:"maxInflight"`
		Seat     *int `json:"maxPerSeat"`
		Queue    *int `json:"maxQueue"`
		Timeout  *int `json:"queueTimeoutMs"`
	}
	if err != nil || len(raw) > 4096 || json.Unmarshal(raw, &v, json.RejectUnknownMembers(true)) != nil ||
		v.Inflight == nil || v.Seat == nil || v.Queue == nil || v.Timeout == nil {
		return haedge.Limits{}, fmt.Errorf("invalid admission snapshot")
	}
	fields := map[string]*int{"HA_EDGE_MAX_INFLIGHT": v.Inflight, "HA_EDGE_MAX_PER_SEAT": v.Seat, "HA_EDGE_MAX_QUEUE": v.Queue, "HA_EDGE_QUEUE_TIMEOUT_MS": v.Timeout}
	return edgeLimits(func(k string) string {
		if n := fields[k]; n != nil {
			return strconv.Itoa(*n)
		}
		return get(k)
	})
}

func admissionPath(dir, id string) string { return filepath.Join(dir, id+".limits.json") }

func watchAdmission(path string, e *haedge.Edge) {
	changes := make(chan os.Signal, 1)
	signal.Notify(changes, syscall.SIGHUP)
	go func() {
		for range changes {
			limits, err := admissionSnapshot(path, false, os.Getenv)
			if err != nil || e.UpdateAdmission(limits) != nil {
				log.Print("admission update rejected, retained current limits")
				continue
			}
			log.Printf("updated admission limits inflight=%d perSeat=%d queue=%d timeout=%s", limits.MaxInflight, limits.MaxPerSeat, limits.MaxQueue, limits.QueueTimeout)
		}
	}()
}
