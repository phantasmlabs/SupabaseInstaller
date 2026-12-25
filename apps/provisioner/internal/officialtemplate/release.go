package officialtemplate

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
)

//go:embed releases.json
var reviewed []byte

type Release struct {
	Ref    string            `json:"ref"`
	Commit string            `json:"commit"`
	SHA256 string            `json:"sha256"`
	Files  map[string]string `json:"files"`
	SQL    map[string]string `json:"sql"`
}

func (s Snapshot) Release() (Release, error) {
	if !tagPattern.MatchString(s.Ref) || !commitPattern.MatchString(s.Commit) || !MatchesDigest(s.Files, s.SHA256) {
		return Release{}, errors.New("release requires a verified snapshot with commit")
	}
	r := Release{s.Ref, s.Commit, s.SHA256, map[string]string{}, map[string]string{}}
	for name, b := range s.Files {
		r.Files[name] = fmt.Sprintf("%x", sha256.Sum256(b))
		if strings.HasPrefix(name, "volumes/db/") && strings.HasSuffix(name, ".sql") {
			r.SQL[name] = r.Files[name]
		}
	}
	return r, nil
}

// DeployedSource separates discovery (Source.Resolve) from the deployment pin.
type DeployedSource struct{ *Source }

func (s DeployedSource) Resolve(ctx context.Context, ref string, update bool) (Snapshot, error) {
	var catalog struct {
		Schema, ConfigSchema int
		Selected             string
		Releases             map[string]Release
	}
	if json.Unmarshal(reviewed, &catalog) != nil || catalog.Schema != 1 || catalog.ConfigSchema != 1 {
		return Snapshot{}, errors.New("invalid reviewed release catalog")
	}
	if ref == "" || ref == "self-hosted/latest" {
		update = true
		ref = catalog.Selected
	}
	pin, ok := catalog.Releases[ref]
	if !ok && update {
		return Snapshot{}, errors.New("unreviewed release")
	}
	snap, err := s.Source.Resolve(ctx, ref, false)
	if err != nil || !ok {
		return snap, err
	}
	// A legacy cache can obtain provenance only through an exact reviewed content match.
	if snap.Commit == "" && snap.SHA256 == pin.SHA256 {
		snap.Commit = pin.Commit
	}
	actual, err := snap.Release()
	if err != nil || !reflect.DeepEqual(actual, pin) {
		return Snapshot{}, errors.New("release differs from reviewed manifest")
	}
	return snap, nil
}

// PinCompose uses the multi-platform index so a remote daemon selects its own
// platform. A platform manifest or config digest cannot stand in for the index.
func (s Snapshot) PinCompose(compose map[string]any) error {
	var doc struct {
		Releases  map[string]Release
		Platforms map[string]map[string]struct{ Index, Manifest, Config string }
	}
	if err := json.Unmarshal(reviewed, &doc); err != nil {
		return err
	}
	release, ok := doc.Releases[s.Ref]
	if !ok {
		// Retain a legacy project's existing configuration.
		return nil
	}
	if s.SHA256 != release.SHA256 {
		return errors.New("compose release identity conflict")
	}
	services, ok := compose["services"].(map[string]any)
	if !ok {
		return errors.New("missing compose services")
	}
	for name, item := range services {
		if item == nil {
			continue
		}
		svc, ok := item.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid service %s", name)
		}
		tag, ok := svc["image"].(string)
		if !ok {
			return fmt.Errorf("missing service image %s", name)
		}
		var index string
		for _, platform := range []string{"linux/amd64", "linux/arm64"} {
			digest := doc.Platforms[platform][tag]
			if !imageDigest.MatchString(digest.Index) || !imageDigest.MatchString(digest.Manifest) || !imageDigest.MatchString(digest.Config) || index != "" && index != digest.Index {
				return fmt.Errorf("unreviewed image for %s on %s", name, platform)
			}
			index = digest.Index
		}
		svc["image"] = tag + "@" + index
	}
	return nil
}

var imageDigest = regexp.MustCompile("^sha256:[a-f0-9]{64}$")

func (s Snapshot) CheckTransition(ref, sum string) error {
	var doc struct {
		Releases      map[string]Release
		Compatibility struct {
			Compose map[string]struct {
				To, Postgres string
				Checks       []string
			}
		}
	}
	if err := json.Unmarshal(reviewed, &doc); err != nil {
		return err
	}
	prior, ok := doc.Releases[ref]
	if !ok || prior.SHA256 != sum {
		return errors.New("unknown official baseline; review file differences before deployment")
	}
	if ref == s.Ref && sum == s.SHA256 {
		return nil
	}
	plan := doc.Compatibility.Compose[ref]
	if plan.To != s.Ref || doc.Releases[s.Ref].SHA256 != s.SHA256 || plan.Postgres != "supabase/postgres:17.6.1.136" || !reflect.DeepEqual(plan.Checks, []string{"storage-rls", "edge-runtime-1.82"}) {
		return errors.New("separate verified database and service migration required")
	}
	return nil
}

// VisitCached never grants ownership from a self-declared cache checksum.
func (s DeployedSource) VisitCached(visit func(map[string][]byte)) error {
	var doc struct{ Releases map[string]Release }
	if err := json.Unmarshal(reviewed, &doc); err != nil {
		return err
	}
	for ref, pin := range doc.Releases {
		snap, err := s.load(ref)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if snap.SHA256 != pin.SHA256 || snap.Commit != "" && snap.Commit != pin.Commit {
			return errors.New("cached history differs from reviewed release")
		}
		visit(snap.Files)
	}
	return nil
}
