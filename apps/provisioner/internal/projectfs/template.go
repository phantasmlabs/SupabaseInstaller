package projectfs

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"supabase-manager/internal/contracts"
)

const mainWorker = "volumes/functions/main/index.ts"
const snapshotDir = ".manager-template/files/"

// Keep the verified source intact. Derive both the previous and next managed
// worker from it so an operator edit never looks like a generated override.
func workerSource(source []byte, cfg contracts.FunctionsConfig) ([]byte, error) {
	if field, msg := cfg.WorkerLimitsError(); field != "" {
		return nil, fmt.Errorf("%s: %s", field, msg)
	}
	for _, limit := range []struct {
		name  string
		value *int
	}{
		{"workerTimeoutMs", cfg.WorkerTimeoutMs}, {"memoryLimitMb", cfg.MemoryLimitMb},
	} {
		if limit.value == nil {
			continue
		}
		declaration := regexp.MustCompile(`(?m)^([ \t]*const[ \t]+` + limit.name + `[ \t]*=[ \t]*)[0-9][0-9_* \t]*(;?\r?)$`)
		if len(declaration.FindAllIndex(source, 2)) != 1 || !bytes.Contains(source, []byte("EdgeRuntime.userWorkers.create(")) {
			return nil, fmt.Errorf("unsupported official main worker: cannot set %s", limit.name)
		}
		source = declaration.ReplaceAll(source, []byte("${1}"+strconv.Itoa(*limit.value)+"${2}"))
	}
	return source, nil
}

type templateFile struct {
	data []byte
	mode fs.FileMode // zero means absent
}
type templateChange struct {
	name          string
	before, after templateFile
}
type templatePlan struct {
	root    string
	changes []templateChange
	applied int
}

// Reject links in every component, including links to another project file.
func readTemplateFile(root, name string) (templateFile, error) {
	var empty templateFile
	if !safeTemplatePath(name) {
		return empty, fmt.Errorf("unsafe official template path %q", name)
	}
	path := root
	parts := strings.Split(name, "/")
	for i, part := range parts {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return empty, nil
		}
		if err != nil {
			return empty, err
		}
		if i < len(parts)-1 && info.IsDir() {
			continue
		}
		if i != len(parts)-1 || !info.Mode().IsRegular() || info.Mode().Perm() == 0 {
			return empty, fmt.Errorf("unsafe runtime file %s", name)
		}
		data, err := os.ReadFile(path)
		return templateFile{data, info.Mode().Perm()}, err
	}
	return empty, errors.New("invalid runtime path")
}

func managedVolume(name string) bool {
	if name == "volumes/functions/deno.jsonc" || name == "volumes/db/privileges.sql" || name == "volumes/db/roles.sql" {
		return true
	}
	for _, prefix := range []string{"volumes/api/", "volumes/logs/", "volumes/proxy/", "volumes/realtime/", "volumes/pooler/", "volumes/functions/main/"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func planTemplate(root string, files RuntimeFiles, bootstrap bool) (*templatePlan, error) {
	plan := &templatePlan{root: root}
	limits := files.Functions.WorkerTimeoutMs != nil || files.Functions.MemoryLimitMb != nil
	previousLimits := files.PreviousFunctions.WorkerTimeoutMs != nil || files.PreviousFunctions.MemoryLimitMb != nil
	if field, message := files.Functions.WorkerLimitsError(); field != "" {
		return nil, fmt.Errorf("%s: %s", field, message)
	}
	if (limits || previousLimits) && len(files.TemplateFiles[mainWorker]) == 0 {
		return nil, errors.New("official main worker missing")
	}
	if len(files.TemplateFiles) == 0 {
		return plan, nil
	}
	names := make([]string, 0, len(files.TemplateFiles))
	for name := range files.TemplateFiles {
		if !safeTemplatePath(name) {
			return nil, fmt.Errorf("unsafe official template path %q", name)
		}
		names = append(names, name)
	}
	if files.OnlyWorker {
		if !limits && !previousLimits {
			return plan, nil
		}
		names = []string{mainWorker}
	} else {
		// Remove retired snapshot entries, and only their unchanged live counterparts.
		dir := filepath.Join(root, snapshotDir)
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == dir && errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.IsDir() {
				return nil
			}
			name, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			if _, ok := files.TemplateFiles[name]; !ok {
				names = append(names, name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(names)
	for _, name := range names {
		data, exists := files.TemplateFiles[name]
		old, err := readTemplateFile(root, snapshotDir+name)
		if err != nil {
			return nil, err
		}
		if !files.OnlyWorker && (exists != (old.mode != 0) || !bytes.Equal(old.data, data)) {
			next := templateFile{}
			if exists {
				next = templateFile{data, 0600}
			}
			plan.changes = append(plan.changes, templateChange{snapshotDir + name, old, next})
		}
		db := strings.HasPrefix(name, "volumes/db/")
		bootstrapAsset := db || (!strings.HasPrefix(name, "volumes/") && !strings.HasPrefix(name, ".") && name != "docker-compose.yml" && name != "project.json")
		if !managedVolume(name) && !(bootstrap && exists && bootstrapAsset) {
			continue
		}
		live, err := readTemplateFile(root, name)
		if err != nil {
			return nil, err
		}
		if db && (live.mode != 0 || !exists) {
			continue
		}
		previous := old.data
		if name == mainWorker {
			// Earlier syncs could leave the project snapshot behind the tag.
			// A settings edit must keep the installed worker until an explicit sync.
			if files.OnlyWorker && old.mode != 0 {
				data = old.data
			}
			if old.mode != 0 {
				previous, err = workerSource(previous, files.PreviousFunctions)
				if err != nil {
					return nil, err
				}
			}
			data, err = workerSource(data, files.Functions)
			if err != nil {
				return nil, err
			}
		}
		if live.mode != 0 && (old.mode == 0 || !bytes.Equal(live.data, previous)) {
			if name == mainWorker && !bytes.Equal(live.data, data) && (limits || previousLimits) {
				return nil, errors.New("local main worker differs from managed source; back up and restore the official main worker before changing limits")
			}
			continue
		}
		// Realtime runs as nobody. Repair the old installer mode even when
		// the managed script itself has not changed.
		realtimeEntry := name == "volumes/realtime/docker-entrypoint.sh"
		if exists == (live.mode != 0) && bytes.Equal(live.data, data) && !(realtimeEntry && live.mode == 0700) {
			continue
		}
		next := templateFile{}
		if exists {
			mode := fs.FileMode(0600)
			if db {
				mode = 0644
			} else if realtimeEntry {
				mode = 0755
			} else if strings.HasSuffix(name, ".sh") {
				mode = 0700
			}
			next = templateFile{data, mode}
		}
		plan.changes = append(plan.changes, templateChange{name, live, next})
	}
	return plan, nil
}

func (p *templatePlan) replace(name string, from, to templateFile) error {
	current, err := readTemplateFile(p.root, name)
	if err != nil {
		return err
	}
	if current.mode != from.mode || !bytes.Equal(current.data, from.data) {
		return fmt.Errorf("runtime file changed during update: %s", name)
	}
	path := filepath.Join(p.root, name)
	if to.mode == 0 {
		return os.Remove(path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return writeAtomic(dir, filepath.Base(path), to.data, to.mode)
}

func (p *templatePlan) apply() error {
	for _, change := range p.changes {
		if err := p.replace(change.name, change.before, change.after); err != nil {
			return errors.Join(err, p.rollback())
		}
		p.applied++
	}
	return nil
}

func (p *templatePlan) rollback() error {
	for p.applied > 0 {
		change := p.changes[p.applied-1]
		if err := p.replace(change.name, change.after, change.before); err != nil {
			return err
		}
		p.applied--
	}
	return nil
}
