package nodeapi

import (
	"context"
	"encoding/json/v2"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResidentTakeover(t *testing.T) {
	for _, mode := range []string{"controller", "replica", "combined"} {
		t.Run(mode, func(t *testing.T) {
			dir, doc := takeoverFixture(t, mode != "replica", mode != "controller")
			root := t.TempDir()
			var addr string
			if doc.Replica != nil {
				l, e := net.Listen("tcp4", "127.0.0.1:0")
				if e != nil {
					t.Fatal(e)
				}
				addr = l.Addr().String()
				defer l.Close()
				doc.Replica.Address = addr
				if len(doc.Standbys) > 0 {
					doc.Standbys[0].Sample.Address = addr
				}
				raw, e := json.Marshal(doc)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(filepath.Join(dir, "takeover.json"), raw, 0600); e != nil {
					t.Fatal(e)
				}
				if _, e := LoadTakeoverService(dir, root, doc.NodeID, doc.Generation); e == nil {
					t.Fatal("missing local images accepted")
				}
				for _, k := range []string{"NODE_HA_ETCD_IMAGE", "NODE_HA_STANDBY_IMAGE"} {
					t.Setenv(k, "sha256:"+strings.Repeat("a", 64))
				}
				s, e := LoadTakeoverService(dir, root, doc.NodeID, doc.Generation)
				if e != nil {
					t.Fatal(e)
				}
				if s.Start() == nil {
					t.Fatal("bound occupied port")
				}
				s.Close()
				l.Close()
			}
			load := func() *TakeoverService {
				t.Helper()
				s, e := LoadTakeoverService(dir, root, doc.NodeID, doc.Generation)
				if e != nil {
					t.Fatal(e)
				}
				t.Cleanup(s.Close)
				return s
			}
			first := load()
			if e := first.Start(); e != nil {
				t.Fatal(e)
			}
			if first.Start() == nil {
				t.Fatal("started twice")
			}
			second := load()
			if second.Start() == nil {
				t.Fatal("concurrent enrollment owner")
			}
			first.Close()
			if first.Start() == nil {
				t.Fatal("reused closed service")
			}
			if e := second.Start(); e != nil {
				t.Fatal(e)
			}
			if addr != "" {
				if l, e := net.Listen("tcp4", addr); e == nil {
					l.Close()
					t.Fatal("sampler was not bound")
				}
			}
			if e := os.Chmod(filepath.Join(dir, "takeover.json"), 0644); e != nil {
				t.Fatal(e)
			}
			if e := second.owned(context.Background(), func() error { t.Fatal("operation after configuration changed"); return nil }); e == nil {
				t.Fatal("unsafe ownership")
			}
			select {
			case <-second.done:
			case <-time.After(5 * time.Second):
				t.Fatal("service did not release stale enrollment")
			}
			if addr != "" {
				l, e := net.Listen("tcp4", addr)
				if e != nil {
					t.Fatal(e)
				}
				l.Close()
			}
		})
	}
}
