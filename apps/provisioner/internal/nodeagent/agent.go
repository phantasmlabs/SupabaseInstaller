package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

// Setup consumes the invitation on stdin only. Neither the token nor key
// material is part of the process arguments, environment or setup output.
func Setup(ctx context.Context, input io.Reader, output io.Writer) error {
	dir := os.Getenv("NODE_STATE_DIR")
	if err := checkDir(dir); err != nil {
		return err
	}
	return withLock(dir, func() error {
		switch os.Getenv("NODE_ACTION") {
		case "prepare":
			staged, err := prepare(dir, os.Getenv("NODE_ID"), os.Getenv("NODE_ADDRESS"))
			if err != nil {
				return err
			}
			return json.NewEncoder(output).Encode(map[string]string{"id": staged.ID, "address": staged.Address, "fingerprint": nodeidentity.Fingerprint(staged.Pair.Certificate)})
		case "join":
			return join(ctx, dir, os.Getenv("NODE_MANAGER_URL"), os.Getenv("NODE_CA_FILE"), input)
		default:
			return errors.New("invalid NODE_ACTION")
		}
	})
}

type localHost struct{ *health.DockerSource }

// This process runs with host networking. Check native listeners in addition
// to Docker-published bindings. Any probe failure must fail closed.
func (h localHost) HostPortAvailable(ctx context.Context, port int) (bool, error) {
	available, err := h.DockerSource.HostPortAvailable(ctx, port)
	if err != nil || !available {
		return false, err
	}
	// On some hosts a wildcard listener can coexist with a more specific
	// loopback binding. Probe both explicitly and handle IPv6-only listeners.
	for _, ip := range []string{"127.0.0.1", "0.0.0.0", "::1", "::"} {
		network := "tcp4"
		if ip == "::" || ip == "::1" {
			network = "tcp6"
		}
		listener, err := (&net.ListenConfig{}).Listen(ctx, network, net.JoinHostPort(ip, strconv.Itoa(port)))
		if errors.Is(err, syscall.EADDRINUSE) {
			return false, nil
		}
		if network == "tcp6" && (errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL)) {
			continue
		}
		if err != nil {
			return false, err
		}
		if err := listener.Close(); err != nil {
			return false, err
		}
	}
	return true, nil
}

func Server() (*http.Server, func(), error) {
	dir, root := os.Getenv("NODE_STATE_DIR"), os.Getenv("NODE_PROJECT_ROOT")
	if err := checkDir(dir); err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(root)
	if err != nil || !filepath.IsAbs(root) || !info.IsDir() {
		return nil, nil, errors.New("invalid NODE_PROJECT_ROOT")
	}
	st, err := load(dir, active)
	if err != nil || st.ID != st.Grant.NodeID {
		return nil, nil, errors.New("node is not enrolled")
	}
	cfg, err := nodeidentity.PeerTLS(st.ID, st.Address, st.Grant.Generation, st.Pair, st.Grant.ManagerCertificate, true, time.Now())
	if err != nil {
		return nil, nil, err
	}
	source, err := health.NewDockerSource("unix:///var/run/docker.sock")
	if err != nil {
		return nil, nil, err
	}
	runtime, managedTLS, closeRoot, err := runtimeHandler(st.ID, root, source)
	if err != nil {
		return nil, nil, err
	}
	srv := &http.Server{Addr: st.Address, TLSConfig: cfg, Handler: nodeapi.NewAgentHandler(st.ID, st.Grant.Generation, localHost{source}, root, runtime, managedTLS),
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 8192}
	if runtime != nil {
		srv.ReadTimeout = 45 * time.Minute
		srv.WriteTimeout = 46 * time.Minute
	}
	return srv, closeRoot, nil
}

// ListenAndServe signals the installer only after the configured private
// address has been bound. The installer supplies a fresh tmpfs per start.
func ListenAndServe(server *http.Server) error {
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	if path := os.Getenv("NODE_READY_FILE"); path != "" {
		if err := os.WriteFile(path, []byte("ready\n"), 0600); err != nil {
			return err
		}
		defer os.Remove(path)
	}
	return server.ServeTLS(listener, "", "")
}
