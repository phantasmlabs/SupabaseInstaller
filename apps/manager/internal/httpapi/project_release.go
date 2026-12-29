package httpapi

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

var errReleaseBusy = errors.New("project release in progress")
var errReleaseGate = errors.New("unverified project release")

// ProjectReleaseLease uses the already approved, read-only release file. Every
// caller needs a separate open file description. A process-wide flock would
// allow the first reader to release the other requests' locks.
func ProjectReleaseLease(database, pin string) (func() (func(), error), error) {
	if !filepath.IsAbs(database) || !inventoryDigest.MatchString(pin) {
		return nil, errReleaseGate
	}
	path := filepath.Join(filepath.Dir(database), "upgrade-"+pin+".release")
	first, err := os.Lstat(path)
	if err != nil || first.Mode() != 0444 || first.Size() != 64 {
		return nil, errReleaseGate
	}
	return func() (func(), error) {
		f, e := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if e != nil {
			return nil, errReleaseGate
		}
		info, e := f.Stat()
		if e != nil || !os.SameFile(first, info) || info.Mode() != 0444 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			f.Close()
			return nil, errReleaseGate
		}
		if e = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); e != nil {
			f.Close()
			if errors.Is(e, unix.EWOULDBLOCK) {
				return nil, errReleaseBusy
			}
			return nil, errReleaseGate
		}
		data, e := io.ReadAll(io.LimitReader(f, 65))
		current, statErr := os.Lstat(path)
		if e != nil || string(data) != pin || statErr != nil || !os.SameFile(info, current) || current.Mode() != 0444 {
			f.Close()
			return nil, errReleaseGate
		}
		return func() { f.Close() }, nil
	}, nil
}

func projectReleaseGuard(o RouterOptions, next http.Handler) http.Handler {
	if o.ProjectLease == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release, err := o.ProjectLease()
		if err != nil {
			w.Header().Set("Cache-Control", "no-store")
			if errors.Is(err, errReleaseBusy) {
				writeError(w, http.StatusConflict, "INSTALLER_MAINTENANCE", "Installer maintenance is in progress. No project request was sent.")
			} else {
				writeError(w, http.StatusServiceUnavailable, "UNVERIFIED_RELEASE", "The project release could not be verified.")
			}
			return
		}
		defer release()
		next.ServeHTTP(w, r)
	})
}
