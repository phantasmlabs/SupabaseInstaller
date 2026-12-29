//go:build integration

package hapgprimary

import (
	"context"
	"os"
	"testing"
	"time"
)

func awaitJointSignal(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	for {
		if _, e := os.Stat("/tmp/" + name); e == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiting for", name)
		case <-time.After(100 * time.Millisecond):
		}
	}
}
