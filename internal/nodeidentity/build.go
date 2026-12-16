package nodeidentity

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime"
	"sync"
)

// Older Managers strictly decode heartbeat JSON. An optional, separate probe
// keeps that wire format stable and allows old Agents to return 404.
const BuildPath = "/internal/v1/node/build"

type AgentBuild struct {
	SHA256       string   `json:"sha256"`
	Capabilities []string `json:"capabilities"`
}

// Hash the running executable once, never a user-selected path. Linux's
// process link still points to the running inode during an atomic upgrade.
var RunningBinarySHA256 = sync.OnceValues(func() (string, error) {
	path := "/proc/self/exe"
	if runtime.GOOS != "linux" {
		var err error
		path, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if n, err := io.Copy(h, f); err != nil || n == 0 {
		return "", ErrIdentity
	}
	return hex.EncodeToString(h.Sum(nil)), nil
})
