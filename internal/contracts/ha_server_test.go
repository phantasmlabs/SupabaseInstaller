package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidServerSlug(t *testing.T) {
	for _, valid := range []string{"0", "a", "3a", "my-db", "a--0", strings.Repeat("a", 63)} {
		if !ValidServerSlug(valid) {
			t.Errorf("rejected a valid DNS label %q", valid)
		}
	}
	for _, invalid := range []string{"", "-", "-a", "a-", "Db", "a_b", "a.b", "aa/b", " db", "db\n", "数据库", strings.Repeat("a", 64)} {
		if ValidServerSlug(invalid) {
			t.Errorf("accepted an invalid DNS label %q", invalid)
		}
	}
}

func TestHAServerWireFields(t *testing.T) {
	check := func(v any, names ...string) {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil || len(fields) != len(names) {
			t.Fatalf("unexpected fields in %s", data)
		}
		for _, name := range names {
			if _, present := fields[name]; !present {
				t.Fatalf("missing field %q", name)
			}
		}
	}
	check(HAServer{}, "id", "allocationId", "scope", "slug", "state", "configSha256", "manifestSha256", "generation", "createdAt", "members")
	check(HAServerMember{}, "seat", "nodeId", "generation", "initialization", "ports", "replicas")
}
