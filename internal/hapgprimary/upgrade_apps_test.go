package hapgprimary

import (
	"os/exec"
	"testing"
)

func TestAppServiceUpgradeBinding(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3")
	}
	if out, err := exec.Command(python, "-I", "-B", "testdata/upgrade_apps.py").CombinedOutput(); err != nil {
		t.Fatalf("upgrade binding: %v %s", err, out)
	}
}
