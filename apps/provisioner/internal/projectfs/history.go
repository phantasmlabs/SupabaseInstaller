package projectfs

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strings"
)

// These are recognition fingerprints only, from the last bundled release
// (90d110a6). Early installations may have no project or global cache.
// No runtime source is installed from this list.
var legacyDigests = map[string]string{
	"volumes/api/envoy/cds.yaml":                  "1d7514b891370ed27c25911df008887402e16ab09273e6e433225bb7f09f7905",
	"volumes/api/envoy/docker-entrypoint.sh":      "7ae0abaa8d76332d001e60dc29d4f29985890f89e04ee78489abbf680495631d",
	"volumes/api/envoy/envoy.yaml":                "3697f23b0be9ec5b829f937c600eb9b878f1f778ab510b42ad5e4f14742447e9",
	"volumes/api/envoy/lds.template.yaml":         "55f5b61fff7409a29f7fe2a0d4a35ba77cf83f849eb411ab89602b3f364f81bd",
	"volumes/api/kong-entrypoint.sh":              "399394576635f7477dfee32e870f509567fc496f0dc86a5a6611f58d1099031f",
	"volumes/api/kong.yml":                        "acdce0ff4ac9e1dfa496733df7ca97cc89a9632de4b727af3f3a0d600ada2db7",
	"volumes/functions/main/index.ts":             "5fb63babd5ebe7fda6f2e541fa9b4e3513a7514f8fa511ad7fdb37f46d2b9a95",
	"volumes/logs/vector.yml":                     "8f9fa080e3cd8107ac3e6d3bf8d6aa8959b6845d3cd8d5144fb8f28a45607a41",
	"volumes/pooler/pooler.exs":                   "8c53d0f0e07bec71064438c9f905c8aa441dac0a93fdf7ec12d697c4faffb0e9",
	"volumes/proxy/caddy/Caddyfile":               "cd092025e89ef8ca592ecdb07b8d04a08bb91dc2e0e632aa7f9de11358a63d8e",
	"volumes/proxy/nginx/supabase-nginx.conf.tpl": "d58aea487a0dd0c96c11b9dff720a3f1bc7426ecee128a38bf024af1c4af9131",
}

type fileFingerprint struct {
	path string
	sum  [32]byte
}

// The old bundled worker had no download cache. Reverse only exact overrides
// recorded in the previous configuration, then check the ENTIRE source hash
// and round-trip it through the normal renderer. Never infer ownership from
// the two constants alone.
func (files RuntimeFiles) legacyOverride(live []byte) bool {
	cfg := files.PreviousFunctions
	if cfg.MemoryLimitMb == nil && cfg.WorkerTimeoutMs == nil {
		return false
	}
	raw := live
	for _, field := range []struct {
		name, original string
		value          *int
	}{
		{"memoryLimitMb", "150", cfg.MemoryLimitMb},
		{"workerTimeoutMs", "1 * 60 * 1000", cfg.WorkerTimeoutMs},
	} {
		if field.value != nil {
			prefix := "  const " + field.name + " = "
			raw = bytes.Replace(raw, []byte(fmt.Sprintf("%s%d\n", prefix, *field.value)), []byte(prefix+field.original+"\n"), 1)
		}
	}
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != legacyDigests[mainWorker] {
		return false
	}
	rendered, err := workerSource(raw, cfg)
	return err == nil && bytes.Equal(rendered, live)
}

func (files RuntimeFiles) historyMatcher() func(string, []byte) (bool, error) {
	var known map[fileFingerprint]bool
	return func(name string, live []byte) (bool, error) {
		sum := sha256.Sum256(live)
		if legacyDigests[name] == fmt.Sprintf("%x", sum) || (name == mainWorker && files.legacyOverride(live)) {
			return true, nil
		}
		if files.VisitCached == nil {
			return false, nil
		}
		if known == nil {
			known = make(map[fileFingerprint]bool)
			err := files.VisitCached(func(snapshot map[string][]byte) {
				for path, data := range snapshot {
					if !managedVolume(path) || strings.HasPrefix(path, "volumes/db/") {
						continue
					}
					known[fileFingerprint{path, sha256.Sum256(data)}] = true
					if path == mainWorker {
						if rendered, err := workerSource(data, files.PreviousFunctions); err == nil {
							known[fileFingerprint{path, sha256.Sum256(rendered)}] = true
						}
					}
				}
			})
			if err != nil {
				return false, err
			}
		}
		return known[fileFingerprint{name, sum}], nil
	}
}
