package haapps

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// FunctionRelease identifies a reviewed Edge artifact, by content digest
// (not a ZIP digest). Only trusted code belongs in the private cluster network.
// Only the dispatcher verifies credentials. The worker gets no signing key.
type FunctionRelease struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

var serverIDPattern = regexp.MustCompile("^[a-f0-9]{32}$")

func (f FunctionRelease) valid() bool {
	return contracts.ValidHAFunctionName(f.Name) && digest.MatchString("sha256:"+f.SHA256)
}

func (f FunctionRelease) filename() string { return f.Name + "-" + f.SHA256 + ".ts" }

func (r Runner) openFunctions(serverID string, create bool) (int, error) {
	if !serverIDPattern.MatchString(serverID) || strings.ContainsAny(r.Root, ",\"\r\n") {
		return -1, unavailable
	}
	root, err := haagentfs.OpenRoot(r.Root)
	if err != nil {
		return -1, unavailable
	}
	defer unix.Close(root)
	return haagentfs.PrivateDir(root, ".ha-functions-"+serverID, create)
}

func (f FunctionRelease) verify(dir int, stage bool) ([]string, error) {
	src, err := haagentfs.ReadFile(dir, f.filename(), contracts.MaxFunctionArchiveBytes)
	defer clear(src)
	if err != nil || len(src) == 0 || fmt.Sprintf("%x", sha256.Sum256(src)) != f.SHA256 {
		return nil, unavailable
	}
	if src[0] != 0 {
		return nil, nil
	}
	files, err := contracts.UnpackHAFunction(src)
	if err != nil {
		return nil, unavailable
	}
	names := make([]string, 0, len(files))
	for name, data := range files {
		file := f.module(name)
		if stage {
			if err := haagentfs.PublishFile(dir, dir, file, data); err != nil && !errors.Is(err, unix.EEXIST) {
				return nil, unavailable
			}
		}
		saved, err := haagentfs.ReadFile(dir, file, contracts.MaxHAFunctionSourceBytes)
		match := err == nil && bytes.Equal(data, saved)
		clear(saved)
		if !match {
			return nil, unavailable
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}
func (f FunctionRelease) module(name string) string {
	return fmt.Sprintf("%s-%x.ts", f.SHA256, sha256.Sum256([]byte(name)))
}

// StageFunction publishes one immutable source file. Repeating the same
// deployment reuses a verified release. Selection is explicit via Runner.Functions.
func (r Runner) StageFunction(serverID, name string, source []byte) (FunctionRelease, error) {
	if !contracts.ValidHAFunctionArtifact(source) && (len(source) == 0 || len(source) > contracts.MaxFunctionArchiveBytes || !utf8.Valid(source) || bytes.IndexByte(source, 0) >= 0 || len(bytes.TrimSpace(source)) == 0) {
		return FunctionRelease{}, unavailable
	}
	f := FunctionRelease{Name: name, SHA256: fmt.Sprintf("%x", sha256.Sum256(source))}
	if !f.valid() {
		return FunctionRelease{}, unavailable
	}
	dir, err := r.openFunctions(serverID, true)
	if err != nil {
		return FunctionRelease{}, unavailable
	}
	defer unix.Close(dir)
	if err := haagentfs.PublishFile(dir, dir, f.filename(), source); err != nil && !errors.Is(err, unix.EEXIST) {
		return FunctionRelease{}, unavailable
	}
	if _, err := f.verify(dir, true); err != nil {
		return FunctionRelease{}, unavailable
	}
	return f, nil
}

// Bind a validated RPC to the immutable files used by the worker. Neither
// preflight nor cleanup requires an existing copy of the release.
func (r Runner) provisionFunctions(q contracts.HAAppRequest) (Runner, error) {
	server := q.DCS.Workspace.ServerID
	if len(q.Releases) > 0 {
		if len(r.Functions) > 0 {
			return Runner{}, unavailable
		}
		for _, release := range q.Releases {
			selected := FunctionRelease{Name: release.Name, SHA256: release.SHA256}
			if q.Action == "start" {
				actual, err := r.StageFunction(server, release.Name, release.Source)
				if err != nil || actual != selected {
					return Runner{}, unavailable
				}
			}
			r.Functions = append(r.Functions, selected)
		}
	}
	return r.prepareFunctions(server, q.Action == "stop" || q.Action == "probe")
}

func (r Runner) prepareFunctions(serverID string, skipFiles bool) (Runner, error) {
	if len(r.Functions) == 0 {
		return r, nil
	}
	if len(r.Functions) > 64 {
		return Runner{}, unavailable
	}
	r.Functions = slices.Clone(r.Functions)
	slices.SortFunc(r.Functions, func(a, b FunctionRelease) int { return strings.Compare(a.Name, b.Name) })
	for i, f := range r.Functions {
		if !f.valid() || i > 0 && r.Functions[i-1].Name == f.Name {
			return Runner{}, unavailable
		}
	}
	if !skipFiles {
		dir, err := r.openFunctions(serverID, false)
		if err != nil {
			return Runner{}, unavailable
		}
		defer unix.Close(dir)
		r.modules = make(map[FunctionRelease][]string)
		for _, f := range r.Functions {
			names, err := f.verify(dir, false)
			r.modules[f] = names
			if err != nil {
				return Runner{}, unavailable
			}
		}
	}
	return r, nil
}

func (r Runner) configureEdge(m *member, serverID string, requireJWT bool) {
	if len(r.Functions) == 0 {
		return
	}
	names := make([]string, 0, len(r.Functions))
	for _, f := range r.Functions {
		names = append(names, f.Name)
		if modules := r.modules[f]; len(modules) > 0 {
			for _, name := range modules {
				src := filepath.Join(r.Root, ".ha-functions-"+serverID, f.module(name))
				m.mounts = append(m.mounts, mount{"bind", src, "/home/deno/functions/" + f.Name + "/" + name, true})
			}
			continue
		}
		src := filepath.Join(r.Root, ".ha-functions-"+serverID, f.filename())
		m.mounts = append(m.mounts, mount{"bind", src, "/home/deno/functions/" + f.Name + "/index.ts", true})
	}
	releases, _ := json.Marshal(r.Functions)
	m.bindLabel(string(releases))
	allowed, _ := json.Marshal(names)
	// Preserve the exact legacy command and label so pre-upgrade workers
	// can still be inspected and removed with their original receipts.
	script := workerScript
	if requireJWT {
		m.bindLabel("hs256-v1")
		script = authenticatedWorkerScript
	}
	m.args = []string{"-ec", strings.Replace(script, "__NAMES__", string(allowed), 1)}
}

const workerScript = workerStart + workerServe + workerFetch
const authenticatedWorkerScript = workerStart + jwtVerifier + workerServe + jwtGuard + workerFetch

const workerStart = edgePrelude + `const allowed = new Set(__NAMES__)
`
const workerServe = `Deno.serve({hostname:"0.0.0.0",port:9000}, async req => {
 const path = new URL(req.url).pathname
 if (req.method === "GET" && path === "/health") return new Response("ok")
 const name = path.split("/")[1]
 if (!allowed.has(name)) return new Response(null,{status:404})
`
const workerFetch = ` try {
  const worker = await EdgeRuntime.userWorkers.create({
   servicePath: "/home/deno/functions/"+name, memoryLimitMb:150,
   workerTimeoutMs:60000, noModuleCache:false, importMapPath:null, envVars:[]
  })
  return await worker.fetch(req)
 } catch { return new Response(null,{status:502}) }
})
` + edgeLaunch
