package hamanagement

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"supabase-manager/internal/hapgprimary"
)

const limit = 16 << 10

var nonce = regexp.MustCompile("^[A-Z2-7]{26,128}$")

type query struct {
	Nonce  string
	Target hapgprimary.PowerTarget
	HoldID string
}
type reply[T any] struct {
	Nonce  string
	Result T
}

type bounded struct{ b bytes.Buffer }

func (w *bounded) Write(p []byte) (int, error) {
	if len(p) > limit-w.b.Len() {
		return 0, invalid
	}
	return w.b.Write(p)
}

// Operations are selected from a closed set. Neither the executable path,
// environment nor arguments contain identifiers supplied by a network peer.
func invoke(ctx context.Context, path, operation string, raw []byte) ([]byte, error) {
	if operation != "power-state" && operation != "final-wal" {
		return nil, invalid
	}
	cmd := exec.CommandContext(ctx, path, operation)
	cmd.Dir = filepath.Dir(path)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.Stdin = bytes.NewReader(raw)
	var out bounded
	cmd.Stdout = &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 150 * time.Millisecond
	if cmd.Run() != nil || ctx.Err() != nil {
		return nil, invalid
	}
	return out.b.Bytes(), nil
}

func validReply(operation string, q query, raw []byte) bool {
	switch operation {
	case "power-state":
		var p reply[hapgprimary.PowerState]
		if json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)) != nil || p.Nonce != q.Nonce || p.Result.Target != q.Target {
			return false
		}
		// Forward negative observations too: the witness must invalidate a
		// previously seen lock when a device explicitly reports its release.
		return !p.Result.Off || !p.Result.RestartBlocked || !p.Result.VolumeFenced || resource(p.Result.HoldID)
	case "final-wal":
		var p reply[hapgprimary.OfflineFlush]
		return json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)) == nil && p.Nonce == q.Nonce && p.Result.Target == q.Target && p.Result.HoldID == q.HoldID && p.Result.Timeline == q.Target.Previous.Timeline && p.Result.LSN != 0
	}
	return false
}

type adapter func(context.Context, string, []byte) ([]byte, error)

func (c *enrollment) handler(run adapter) http.Handler {
	busy := make(chan struct{}, 1)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || r.TLS == nil || c.tls.VerifyConnection(*r.TLS) != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var operation string
		switch r.RequestURI {
		case "/internal/v1/ha/power-state":
			operation = "power-state"
		case "/internal/v1/ha/final-wal":
			operation = "final-wal"
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		var q query
		if e != nil || json.Unmarshal(raw, &q, json.RejectUnknownMembers(true)) != nil || !nonce.MatchString(q.Nonce) || q.Target != c.Target ||
			operation == "power-state" && q.HoldID != "" || operation == "final-wal" && !resource(q.HoldID) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2500*time.Millisecond)
		defer cancel()
		if c.verify() != nil || ctx.Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		// Re-encode the validated payload so both parsers see identical inputs.
		request, e := json.Marshal(q)
		if e != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		result, e := run(ctx, operation, request)
		if e != nil || len(result) > limit || !validReply(operation, q, result) || c.verify() != nil || ctx.Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(result)
	})
}

func notify() error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	c, e := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if e != nil {
		return e
	}
	defer c.Close()
	_, e = c.Write([]byte("READY=1"))
	return e
}

func Serve(parent context.Context, dir string) error {
	c, e := load(dir)
	if e != nil {
		return e
	}
	l, e := net.Listen("tcp4", c.Address)
	if e != nil {
		return e
	}
	defer l.Close()
	return c.serve(parent, l, func(ctx context.Context, op string, raw []byte) ([]byte, error) {
		return invoke(ctx, devicePath, op, raw)
	})
}

func (c *enrollment) serve(parent context.Context, l net.Listener, run adapter) error {
	ctx, cancel := context.WithDeadline(parent, c.ExpiresAt)
	defer cancel()
	srv := &http.Server{
		Handler: c.handler(run), ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 5 * time.Second,
		MaxHeaderBytes: 4096, BaseContext: func(net.Listener) context.Context { return ctx }, ErrorLog: log.New(io.Discard, "", 0),
	}
	srv.SetKeepAlivesEnabled(false)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(tls.NewListener(l, c.tls)) }()
	defer func() {
		cancel()
		_ = srv.Close()
		if done != nil {
			<-done
		}
	}()
	if e := notify(); e != nil {
		return e
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return nil
			}
			return invalid
		case err := <-done:
			done = nil
			if parent.Err() != nil && errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case <-ticker.C:
			if e := c.verify(); e != nil {
				return e
			}
		}
	}
}
