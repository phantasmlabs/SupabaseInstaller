package main

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func TestK3sReady(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	project := map[string]string{"cluster": "test", "name": "shop", "namespace": "lab", "id": "ha.k3s-x"}
	pin := strings.Repeat("a", 64)
	matched := `{"cluster":"test","nodes":[{}],"control":{"protocol":1,"release":"` + pin + `","features":["lifecycle","releases","realtime","envoy"]}}`
	for _, test := range []struct {
		body string
		want bool
	}{
		{`{"cluster":"test","nodes":[{}]}`, true},
		{`{"cluster":"wrong","nodes":[{}]}`, false},
		{`{"cluster":"test","nodes":[]}`, false},
		{`{"cluster":"test","error":"stopped"}`, false},
		{matched, true},
		{strings.Replace(matched, pin, strings.Repeat("b", 64), 1), false},
		{strings.Replace(matched, "realtime", "unknown", 1), false},
		{`{"cluster":"test","nodes":[{}],"control":null}`, false},
	} {
		if strings.Contains(test.body, "control") {
			t.Setenv("SBI_PROJECT_CONTROL", pin)
		}
		go func() {
			c, e := l.Accept()
			if e != nil {
				return
			}
			defer c.Close()
			var input struct {
				Project, Namespace, Cluster, ID string
				Request                         struct{ Action string }
			}
			if json.NewDecoder(c).Decode(&input) == nil && input.Project == "shop" && input.Namespace == "lab" && input.Cluster == "test" && input.ID == "ha.k3s-x" && input.Request.Action == "status" {
				c.Write([]byte(test.body))
			}
		}()
		if got := projectReady(context.Background(), path, project); got != test.want {
			t.Fatalf("ready=%v; %s", got, test.body)
		}
	}
}
