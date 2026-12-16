package haapps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// Keep staging and container creation inside the same per-Server lock as
// cleanup. The ordinary app pin is scoped to a single workspace.
func (r Runner) lockArtifacts(ctx context.Context, q contracts.HAAppRequest) (*os.File, error) {
	dir, err := r.openFunctions(q.DCS.Workspace.ServerID, q.Action == "start")
	if q.Action == "stop" && errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, unavailable
	}
	f := os.NewFile(uintptr(dir), "function artifacts")
	if haagentfs.Lock(ctx, dir) != nil || ctx.Err() != nil {
		f.Close()
		return nil, unavailable
	}
	return f, nil
}

// All seats on this host share the Server's cache. A stopped container can
// still pin a bind mount. Wait for the last managed worker to be removed.
func reclaimArtifacts(ctx context.Context, dir *os.File, w contracts.HAWorkspaceRequest, run command) error {
	out, err := containerIDs(ctx, run, "name=^/"+w.Scope+"-functions-")
	if err != nil || ctx.Err() != nil {
		return unavailable
	}
	if out != "" {
		return nil
	}
	// A renamed worker retains its ownership label and mount. Inspect
	// only mount metadata, never the environment or the logs.
	owned, err := containerIDs(ctx, run, "label="+owner)
	if err != nil {
		return unavailable
	}
	for _, id := range strings.Fields(owned) {
		if !dockerID.MatchString(id) {
			return unavailable
		}
		raw, err := run(ctx, nil, "container", "inspect", "--format", "{{json .Mounts}}", id)
		var mounts []mount
		if err != nil || json.Unmarshal(raw, &mounts) != nil {
			return unavailable
		}
		for _, m := range mounts {
			if filepath.Base(filepath.Dir(m.Source)) == ".ha-functions-"+w.ServerID {
				return nil
			}
		}
	}
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return unavailable
	}
	fd := int(dir.Fd())
	for _, name := range names {
		if ctx.Err() != nil {
			return unavailable
		}
		stem, ok := strings.CutSuffix(name, ".ts")
		i := strings.LastIndexByte(stem, '-')
		if !ok || i <= 0 {
			continue
		}
		release := FunctionRelease{Name: stem[:i], SHA256: stem[i+1:]}
		if !release.valid() {
			continue
		}
		// Only remove verified artifacts. Leave damaged files and links
		// for inspection, without preventing shutdown.
		raw, err := haagentfs.ReadFile(fd, name, contracts.MaxFunctionArchiveBytes)
		if err != nil || len(raw) == 0 || fmt.Sprintf("%x", sha256.Sum256(raw)) != release.SHA256 {
			clear(raw)
			continue
		}
		err = release.reclaim(fd, raw)
		clear(raw)
		if err != nil {
			return unavailable
		}
	}
	return dir.Sync()
}

func (f FunctionRelease) reclaim(dir int, raw []byte) error {
	// Remove modules before the archive. After interruption the archive
	// still identifies every remaining module; identical bundles may share them.
	if raw[0] == 0 {
		modules, err := contracts.UnpackHAFunction(raw)
		if err != nil {
			return nil
		}
		for module, source := range modules {
			name := f.module(module)
			saved, err := haagentfs.ReadFile(dir, name, contracts.MaxHAFunctionSourceBytes)
			match := bytes.Equal(saved, source)
			clear(saved)
			if err != nil || saved != nil && !match {
				return nil
			}
			if saved != nil {
				if err := unix.Unlinkat(dir, name, 0); err != nil {
					return err
				}
			}
		}
		if err := unix.Fsync(dir); err != nil {
			return err
		}
	}
	return unix.Unlinkat(dir, f.filename(), 0)
}
