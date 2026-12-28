// Command official-template shares the Provisioner's resolver and cache format
// with offline release builders. Verification never performs a network lookup.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"supabase-manager/apps/provisioner/internal/officialtemplate"
)

func main() {
	cache := flag.String("cache", "", "download into this cache and print the snapshot directory")
	ref := flag.String("ref", "self-hosted/latest", "stable self-hosted release")
	assets := flag.Bool("assets", false, "emit verified bootstrap and pooler assets as JSON")
	withEnvoy := flag.Bool("envoy", false, "include official Envoy documents with -assets")
	manifest := flag.Bool("manifest", false, "export a candidate release entry from a pinned offline snapshot")
	flag.Parse()
	if *withEnvoy && !*assets {
		flag.Usage()
		os.Exit(2)
	}
	if *manifest {
		if *cache != "" || *assets || flag.NArg() != 0 {
			flag.Usage()
			os.Exit(2)
		}
		snapshot, err := officialtemplate.SelectedSnapshot()
		if err == nil {
			var r officialtemplate.Release
			r, err = snapshot.Release()
			if err == nil {
				err = json.NewEncoder(os.Stdout).Encode(r)
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if flag.NArg() != 0 || (*cache != "" && *assets) {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*cache, *ref, *assets, *withEnvoy); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(cache, ref string, assets, withEnvoy bool) error {
	if cache != "" {
		root, err := filepath.Abs(cache)
		if err != nil {
			return err
		}
		source, err := officialtemplate.New(root, nil)
		if err != nil {
			return err
		}
		snapshot, err := source.Resolve(context.Background(), ref, false)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, snapshot.Ref, snapshot.SHA256)
		fmt.Println(filepath.Join(root, strings.ReplaceAll(snapshot.Ref, "/", "_")))
		return nil
	}
	snapshot, err := officialtemplate.SelectedSnapshot()
	if err != nil {
		return err
	}
	if !assets {
		fmt.Println(snapshot.Ref, snapshot.SHA256)
		return nil
	}
	files := map[string][]byte{}
	for _, name := range []string{"webhooks.sql", "jwt.sql", "_supabase.sql", "logs.sql", "pooler.sql", "realtime.sql", "roles.sql", "privileges.sql"} {
		data := snapshot.Files["volumes/db/"+name]
		if len(data) == 0 {
			return errors.New("missing bootstrap file " + name)
		}
		files[name] = data
	}
	payload := map[string]any{"ref": snapshot.Ref, "sha256": snapshot.SHA256, "sql": files, "pooler": snapshot.Files["volumes/pooler/pooler.exs"]}
	if withEnvoy {
		envoy := map[string]any{}
		for _, name := range []string{"envoy.yaml", "cds.yaml", "lds.template.yaml"} {
			var doc map[string]any
			if err := yaml.Unmarshal(snapshot.Files["volumes/api/envoy/"+name], &doc); err != nil || doc == nil {
				return fmt.Errorf("invalid official Envoy asset %s", name)
			}
			envoy[name] = doc
		}
		payload["envoy"] = envoy
	}
	return json.NewEncoder(os.Stdout).Encode(payload)
}
