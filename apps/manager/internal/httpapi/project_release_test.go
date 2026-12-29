package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestProjectReleaseLease(t *testing.T) {
	dir := t.TempDir()
	pin := strings.Repeat("d", 64)
	name := filepath.Join(dir, "upgrade-"+pin+".release")
	if err := os.WriteFile(name, []byte(pin), 0444); err != nil {
		t.Fatal(err)
	}
	lease, err := ProjectReleaseLease(filepath.Join(dir, "manager.db"), pin)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lock := func() error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
	first, err := lease()
	if err != nil {
		t.Fatal(err)
	}
	second, err := lease()
	if err != nil {
		t.Fatal(err)
	}
	first()
	if lock() != unix.EWOULDBLOCK {
		t.Fatal("lost second reader")
	}
	second()
	if lock() != nil {
		t.Fatal("lease not released")
	}
	calls := 0
	h := projectReleaseGuard(RouterOptions{ProjectLease: lease}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(204)
	}))
	request := func(method string, status int, code string) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/api/projects/ha.k3s-test/runtime-settings", nil))
		if w.Code != status || !strings.Contains(w.Body.String(), code) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	request("GET", 409, "INSTALLER_MAINTENANCE")
	request("POST", 409, "INSTALLER_MAINTENANCE")
	f.Close()
	request("GET", 204, "")
	if os.Rename(name, name+".old") != nil || os.WriteFile(name, []byte(pin), 0444) != nil {
		t.Fatal("fixture")
	}
	request("GET", 503, "UNVERIFIED_RELEASE")
	if calls != 1 {
		t.Fatal("request escaped maintenance or was replayed")
	}
}
