package haapps

import (
	"strconv"
	"strings"
	"testing"
)

func TestPostgRESTPoolBudget(t *testing.T) {
	q := request(t)
	r := Runner{Root: t.TempDir(), ReadReplicas: true}
	for _, tc := range []struct{ slots, wait, idle int }{{1, 4, 30}, {7, 4, 30}, {8, 2, 15}, {15, 2, 15}, {16, 1, 10}, {100000, 1, 10}} {
		q.Pool = tc.slots
		for _, svc := range []string{"rest", "rest-ro", "functions"} {
			_, args := r.member(q, svc, 1).create(q)
			want := map[string]int{"PGRST_DB_POOL": tc.slots, "PGRST_DB_POOL_ACQUISITION_TIMEOUT": tc.wait, "PGRST_DB_POOL_MAX_IDLETIME": tc.idle, "PGRST_DB_POOL_MAX_LIFETIME": 1800}
			if svc == "functions" {
				clear(want)
			}
			for i, v := range args {
				if !strings.HasPrefix(v, "PGRST_DB_POOL") {
					continue
				}
				key, val, _ := strings.Cut(v, "=")
				if expected, ok := want[key]; !ok || i == 0 || args[i-1] != "--env" || val != strconv.Itoa(expected) {
					t.Fatalf("pool=%d %s unexpected %s", tc.slots, svc, v)
				}
				delete(want, key)
			}
			if len(want) > 0 {
				t.Fatalf("pool=%d %s missing %v", tc.slots, svc, want)
			}
		}
	}
}
