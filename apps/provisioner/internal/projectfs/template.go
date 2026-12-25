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

	"supabase-manager/apps/provisioner/internal/officialtemplate"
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
	root     string
	changes  []templateChange
	applied  int
	expected map[string]templateFile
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

// TemplateDiff contains managed paths and classifications only. No file content
// or tenant function names leave the project directory.
type TemplateDiff struct {
	BaselineVerified bool
	Changes          map[string]string
}

func PreviewTemplate(root string, files RuntimeFiles) (TemplateDiff, error) {
	report := TemplateDiff{Changes: map[string]string{}}
	files.SyncTemplate = true
	_, err := compareTemplate(root, files, false, &report)
	return report, err
}

func planTemplate(root string, files RuntimeFiles, bootstrap bool) (*templatePlan, error) {
	return compareTemplate(root, files, bootstrap, nil)
}

func compareTemplate(root string, files RuntimeFiles, bootstrap bool, report *TemplateDiff) (*templatePlan, error) {
	plan := &templatePlan{root: root, expected: map[string]templateFile{}}
	var snapshots []templateChange
	history := files.historyMatcher()
	oldFiles := map[string]templateFile{}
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
			name = filepath.ToSlash(name)
			old, err := readTemplateFile(root, snapshotDir+name)
			if err != nil {
				return err
			}
			oldFiles[name] = old
			if _, ok := files.TemplateFiles[name]; !ok {
				names = append(names, name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	trustedPrevious := !files.SyncTemplate
	if files.SyncTemplate {
		previous := make(map[string][]byte, len(oldFiles))
		for name, f := range oldFiles {
			previous[name] = f.data
		}
		trustedPrevious = officialtemplate.MatchesDigest(previous, files.PreviousTemplateSHA256)
		if oldFiles[mainWorker].mode != 0 && len(files.TemplateFiles[mainWorker]) == 0 {
			return nil, errors.New("official main worker missing")
		}
	}
	if report != nil {
		report.BaselineVerified = trustedPrevious
	}
	sort.Strings(names)
	for _, name := range names {
		data, exists := files.TemplateFiles[name]
		old := oldFiles[name]
		if files.OnlyWorker {
			var err error
			old, err = readTemplateFile(root, snapshotDir+name)
			if err != nil {
				return nil, err
			}
		} else {
			next := templateFile{}
			if exists {
				next = templateFile{data, 0600}
			}
			plan.expected[snapshotDir+name] = next
			if exists != (old.mode != 0) || !bytes.Equal(old.data, data) {
				snapshots = append(snapshots, templateChange{snapshotDir + name, old, next})
			}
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
			// Settings edits never change the installed worker release.
			if files.OnlyWorker && old.mode != 0 {
				data = old.data
			}
			if old.mode != 0 && trustedPrevious {
				previous, err = workerSource(old.data, files.PreviousFunctions)
				if err != nil {
					return nil, err
				}
			}
			data, err = workerSource(data, files.Functions)
			if err != nil {
				return nil, err
			}
		}
		matchesTarget := exists && (bytes.Equal(live.data, data) || files.SyncTemplate && bytes.Equal(live.data, files.TemplateFiles[name]))
		matchesPrevious := trustedPrevious && old.mode != 0 && (bytes.Equal(live.data, previous) || bytes.Equal(live.data, old.data))
		if live.mode != 0 && !matchesTarget && !matchesPrevious {
			recognized := false
			if files.SyncTemplate {
				recognized, err = history(name, live.data)
				if err != nil {
					return nil, err
				}
			}
			if !recognized {
				if report != nil {
					report.Changes[name] = "conflict"
					if trustedPrevious && exists && old.mode != 0 && bytes.Equal(old.data, files.TemplateFiles[name]) {
						report.Changes[name] = "local-override"
					}
					continue
				}
				return nil, fmt.Errorf("runtime file conflict: %s differs from verified managed sources. Back up local changes and restore the official file before retrying", name)
			}
		}
		// Realtime runs as nobody. Repair the old installer mode even when
		// the managed script itself has not changed.
		realtimeEntry := name == "volumes/realtime/docker-entrypoint.sh"
		if exists == (live.mode != 0) && bytes.Equal(live.data, data) && !(realtimeEntry && live.mode == 0700) {
			plan.expected[name] = live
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
		plan.expected[name] = next
		if report != nil {
			switch {
			case !exists:
				report.Changes[name] = "upstream-removed"
			case old.mode == 0 && live.mode == 0:
				report.Changes[name] = "added"
			default:
				report.Changes[name] = "managed-update"
			}
		}
		plan.changes = append(plan.changes, templateChange{name, live, next})
	}
	// Publish the project snapshot only after all live writes succeeded.
	plan.changes = append(plan.changes, snapshots...)
	return plan, nil
}

func (p *templatePlan) verify() error {
	for name, want := range p.expected {
		got, err := readTemplateFile(p.root, name)
		if err != nil {
			return err
		}
		if (got.mode == 0) != (want.mode == 0) || !bytes.Equal(got.data, want.data) {
			return fmt.Errorf("runtime file verification failed: %s changed during update", name)
		}
	}
	return nil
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
	if err := p.verify(); err != nil {
		return errors.Join(err, p.rollback())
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
