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
	"strings"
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

type serviceHandler struct {
	http.Handler
	ingress  *nodeapi.WriterIngress
	takeover *nodeapi.TakeoverService
}

func configuredWriter(dir, root, id string, generation int64) (*nodeapi.WriterIngress, error) {
	flag := os.Getenv("NODE_HA_WRITER_INGRESS")
	if flag == "" {
		return nil, nil
	}
	if flag != "1" || os.Getenv("NODE_RUNTIME") != "enabled" {
		return nil, errors.New("invalid NODE_HA_WRITER_INGRESS or runtime disabled")
	}
	if separate := os.Getenv("NODE_HA_WRITER_DIR"); separate != "" {
		if checkDir(separate) != nil || !filepath.IsAbs(root) {
			return nil, errors.New("invalid NODE_HA_WRITER_DIR")
		}
		writer, err := os.Stat(separate)
		if err != nil {
			return nil, errors.New("invalid NODE_HA_WRITER_DIR")
		}
		for _, protected := range []string{dir, filepath.Clean(root)} {
			info, err := os.Stat(protected)
			if err != nil || os.SameFile(writer, info) || protected == "/" || strings.HasPrefix(separate+"/", protected+"/") || strings.HasPrefix(protected+"/", separate+"/") {
				return nil, errors.New("overlapping NODE_HA_WRITER_DIR")
			}
		}
		dir = separate
	}
	if os.Getenv("NODE_ACTION") == "check" {
		if os.Getenv("NODE_HA_CONFIRM_WRITER") == "1" {
			return nil, nodeapi.CheckWriterConfirmation(dir, root, id, generation)
		}
		return nil, nodeapi.CheckWriterIngress(dir, root, id, generation)
	}
	return nodeapi.ResumeWriterIngress(dir, root, id, generation)
}

func configuredTakeover(state, root, id string, generation int64) (*nodeapi.TakeoverService, error) {
	dir := os.Getenv("NODE_HA_TAKEOVER_DIR")
	if dir == "" {
		return nil, nil
	}
	if os.Getenv("NODE_RUNTIME") != "enabled" || checkDir(dir) != nil {
		return nil, errors.New("invalid NODE_HA_TAKEOVER_DIR or runtime disabled")
	}
	cfg, e := os.Stat(dir)
	if e != nil {
		return nil, errors.New("invalid takeover directory")
	}
	for _, other := range []string{state, root, os.Getenv("NODE_HA_WRITER_DIR")} {
		if other == "" {
			continue
		}
		other = filepath.Clean(other)
		info, e := os.Stat(other)
		if e != nil || !filepath.IsAbs(other) || other == "/" || os.SameFile(info, cfg) || strings.HasPrefix(dir+"/", other+"/") || strings.HasPrefix(other+"/", dir+"/") {
			return nil, errors.New("overlapping takeover directory")
		}
	}
	return nodeapi.LoadTakeoverService(dir, root, id, generation)
}

func (h *serviceHandler) close() {
	if h.takeover != nil {
		h.takeover.Close()
	}
	if h.ingress != nil {
		h.ingress.Close()
	}
}

func (h *serviceHandler) start() error {
	if h.ingress != nil {
		if err := h.ingress.Start(); err != nil {
			return err
		}
	}
	if h.takeover != nil {
		return h.takeover.Start()
	}
	return nil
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
	if _, e := nodeapi.CheckWriterRoutes(nil); e != nil {
		return nil, nil, e
	}
	writer, err := configuredWriter(dir, root, st.ID, st.Grant.Generation)
	if err != nil {
		return nil, nil, err
	}
	if writer != nil {
		if err := writer.CheckAgent(st.Address); err != nil {
			return nil, nil, err
		}
	}
	takeover, err := configuredTakeover(dir, root, st.ID, st.Grant.Generation)
	if err != nil {
		return nil, nil, err
	}
	if takeover != nil {
		writerDir := ""
		if os.Getenv("NODE_HA_WRITER_INGRESS") == "1" {
			writerDir = os.Getenv("NODE_HA_WRITER_DIR")
			if writerDir == "" {
				writerDir = dir
			}
		}
		if err := takeover.CheckLocal(st.Address, writerDir, root); err != nil {
			takeover.Close()
			return nil, nil, err
		}
		if os.Getenv("NODE_ACTION") == "check" {
			takeover.Close()
			takeover = nil
		}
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
		if writer != nil || takeover != nil {
			h := &serviceHandler{Handler: srv.Handler, ingress: writer, takeover: takeover}
			srv.Handler = h
			srv.RegisterOnShutdown(h.close)
			cleanup := closeRoot
			closeRoot = func() {
				h.close()
				if cleanup != nil {
					cleanup()
				}
			}
		}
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
	if h, ok := server.Handler.(*serviceHandler); ok {
		defer h.close()
		if err := h.start(); err != nil {
			return err
		}
	}
	if path := os.Getenv("NODE_READY_FILE"); path != "" {
		if err := os.WriteFile(path, []byte("ready\n"), 0600); err != nil {
			return err
		}
		defer os.Remove(path)
	}
	return server.ServeTLS(listener, "", "")
}

// PrepareWriterConfirmation is available via a local exec only, never RPC.
func PrepareWriterConfirmation(ctx context.Context, out io.Writer) error {
	dir, root := os.Getenv("NODE_HA_WRITER_DIR"), os.Getenv("NODE_PROJECT_ROOT")
	if os.Getenv("NODE_ACTION") != "prepare-confirmation" || os.Getenv("NODE_RUNTIME") != "enabled" || os.Getenv("NODE_HA_WRITER_INGRESS") != "1" || checkDir(dir) != nil {
		return errors.New("runtime writer required")
	}
	st, e := load(os.Getenv("NODE_STATE_DIR"), active)
	if e != nil || st.ID != st.Grant.NodeID {
		return errors.New("enrolled node required")
	}
	data, e := nodeapi.PrepareWriterConfirmation(ctx, dir, root, st.ID, st.Grant.Generation)
	if e != nil {
		return e
	}
	_, e = out.Write(data)
	return e
}

// PrepareNextTerm reads one historical grant through local stdin only.
func PrepareNextTerm(in io.Reader, out io.Writer) error {
	writer, takeover := os.Getenv("NODE_HA_WRITER_DIR"), os.Getenv("NODE_HA_TAKEOVER_DIR")
	state, root := os.Getenv("NODE_STATE_DIR"), os.Getenv("NODE_PROJECT_ROOT")
	if os.Getenv("NODE_ACTION") != "prepare-next-term" || os.Getenv("NODE_RUNTIME") != "enabled" || os.Getenv("NODE_HA_WRITER_INGRESS") != "1" || checkDir(writer) != nil || checkDir(takeover) != nil || !filepath.IsAbs(root) || root == "/" {
		return errors.New("runtime replica required")
	}
	st, err := load(state, active)
	if err != nil || st.ID != st.Grant.NodeID {
		return errors.New("enrolled node required")
	}
	raw, err := io.ReadAll(io.LimitReader(in, (16<<10)+1))
	if err != nil {
		return err
	}
	defer clear(raw)
	data, err := nodeapi.PrepareNextTerm(writer, takeover, root, st.ID, st.Address, st.Grant.Generation, raw)
	if err != nil {
		return err
	}
	_, err = out.Write(append(data, '\n'))
	return err
}
