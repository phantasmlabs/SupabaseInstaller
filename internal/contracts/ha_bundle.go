package contracts

import (
	"bytes"
	"errors"
	"math"
	"regexp"
	"slices"
)

// The leading NUL makes these immutable artifacts unambiguous to legacy
// Agents, which reject NUL in single-file TypeScript sources.
const bundlePrefix = "\x00ha1\x00"

var moduleName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,62}\.ts$`)
var errBundle = errors.New("invalid function modules")

// ValidFunctionModuleName checks a single filename, without a directory prefix.
func ValidFunctionModuleName(name string) bool {
	return moduleName.MatchString(name)
}

// The socket-activated K3s Worker has its own bounded transport and storage.
// Native HA Agents still enforce the original bundle format and limits.
const (
	MaxWorkerZipBytes      = 512 << 10
	MaxWorkerFunctionBytes = 256 << 10
	MaxWorkerFunctionFiles = 65 // index.ts plus 64 siblings
	MaxWorkerProjectBytes  = 768 << 10
)

// DeclaredFunctionBytes counts the uncompressed ZIP entries with the same
// framing as packModules. Metadata can reject a ZIP, never authorize one.
func DeclaredFunctionBytes(sizes map[string]uint64) (uint64, error) {
	if _, ok := sizes["index.ts"]; !ok {
		return 0, errBundle
	}
	var total uint64
	if len(sizes) > 1 {
		total = uint64(len(bundlePrefix))
	}
	for name, size := range sizes {
		if !ValidFunctionModuleName(name) || size == 0 {
			return 0, errBundle
		}
		if len(sizes) > 1 {
			total += uint64(len(name) + 2)
		}
		if total > math.MaxInt64 || size > math.MaxInt64-total {
			return 0, errBundle
		}
		total += size
	}
	return total, nil
}

func ValidWorkerModules(files map[string]string) bool {
	if len(files) == 1 {
		return validModuleSource([]byte(files["index.ts"]), MaxWorkerFunctionBytes)
	}
	_, err := packModules(files, MaxWorkerFunctionFiles, MaxWorkerFunctionBytes)
	return err == nil
}

func PackHAFunction(files map[string]string) ([]byte, error) {
	return packModules(files, 16, MaxHAFunctionSourceBytes)
}

func packModules(files map[string]string, count, limit int) ([]byte, error) {
	if len(files) < 2 || len(files) > count || files["index.ts"] == "" {
		return nil, errBundle
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	src := []byte(bundlePrefix)
	for _, name := range names {
		data := []byte(files[name])
		if !ValidFunctionModuleName(name) || !validModuleSource(data, limit) || len(src)+len(name)+len(data)+2 > limit {
			return nil, errBundle
		}
		src = append(src, name...)
		src = append(src, 0)
		src = append(src, data...)
		src = append(src, 0)
	}
	return src, nil
}

// UnpackHAFunction returns views into src. Never pass caller-provided paths
// through to the host filesystem.
func UnpackHAFunction(src []byte) (map[string][]byte, error) {
	if len(src) > MaxHAFunctionSourceBytes || !bytes.HasPrefix(src, []byte(bundlePrefix)) {
		return nil, errBundle
	}
	rest := src[len(bundlePrefix):]
	files := map[string][]byte{}
	last := ""
	for len(rest) > 0 {
		name, tail, ok := bytes.Cut(rest, []byte{0})
		if !ok || !moduleName.Match(name) || string(name) <= last || len(files) >= 16 {
			return nil, errBundle
		}
		data, tail, ok := bytes.Cut(tail, []byte{0})
		if !ok || !ValidHAFunctionSource(data) {
			return nil, errBundle
		}
		last = string(name)
		files[last] = data
		rest = tail
	}
	if len(files) < 2 || files["index.ts"] == nil {
		return nil, errBundle
	}
	return files, nil
}
func ValidHAFunctionArtifact(src []byte) bool {
	if ValidHAFunctionSource(src) {
		return true
	}
	_, err := UnpackHAFunction(src)
	return err == nil
}
