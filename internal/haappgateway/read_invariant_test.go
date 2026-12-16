package haappgateway

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// Use the production matchers on an already normalized path without query
// parameters. Envoy's safe_regex consumes the entire value. Unknown matcher
// types must fail the model rather than silently turning into wildcards.
func replicaAdmission(t testing.TB) func(string, string, string, bool) bool {
	t.Helper()
	raw, err := RenderWithReaders(placements())
	if err != nil {
		t.Fatal(err)
	}
	var config object
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	one := func(v any) object {
		list := v.([]any)
		if len(list) != 1 {
			t.Fatalf("expected singleton, got %d", len(list))
		}
		return list[0].(object)
	}
	listener := one(config["static_resources"].(object)["listeners"])
	manager := one(one(listener["filter_chains"])["filters"])["typed_config"].(object)
	routes := one(manager["route_config"].(object)["virtual_hosts"])["routes"].([]any)
	if len(routes) < 2 || routes[0].(object)["route"].(object)["cluster"] != "rest-ro" ||
		routes[1].(object)["route"].(object)["cluster"] != "rest" ||
		len(routes[1].(object)["match"].(object)) != 1 ||
		routes[1].(object)["match"].(object)["prefix"] != "/rest/v1/" {
		t.Fatal("expected opt-in read route before general REST")
	}
	for _, route := range routes[1:] {
		action := route.(object)["route"].(object)
		if action["cluster"] == "rest-ro" || action["retry_policy"] != nil {
			t.Fatal("unexpected replica route or retry outside opted-in reads")
		}
	}
	match := routes[0].(object)["match"].(object)
	full := func(v any) *regexp.Regexp {
		return regexp.MustCompile(`\A(?:` + v.(object)["regex"].(string) + `)\z`)
	}
	path := full(match["safe_regex"])
	headers := match["headers"].([]any)
	if len(match) != 2 || len(headers) != 3 {
		t.Fatal("update model for changed admission fields")
	}
	var method *regexp.Regexp
	var optIn string
	var override bool
	seen := map[any]bool{}
	for _, header := range headers {
		h := header.(object)
		if len(h) != 2 || seen[h["name"]] {
			t.Fatalf("unexpected header matcher %v", h)
		}
		seen[h["name"]] = true
		if sm, ok := h["string_match"].(object); ok && len(sm) != 1 {
			t.Fatalf("unsupported string matcher %v", sm)
		}
		switch h["name"] {
		case ":method":
			method = full(h["string_match"].(object)["safe_regex"])
		case "x-sbi-read-consistency":
			optIn = h["string_match"].(object)["exact"].(string)
		case "x-http-method-override":
			override = h["present_match"].(bool)
		default:
			t.Fatalf("unknown header %v", h)
		}
	}
	if method == nil || optIn == "" {
		t.Fatal("missing required replica header matcher")
	}
	return func(p, m, consistency string, hasOverride bool) bool {
		return path.MatchString(p) && method.MatchString(m) && optIn == consistency && override == hasOverride
	}
}

func TestReadAdmissionInvariant(t *testing.T) {
	admit := replicaAdmission(t)
	for _, suffix := range []string{"orders", "_", "A0_Z", "rpc/buy", "orders/", "", "0sku", "a-b", "orders%2Fid", "订单", "a.b"} {
		for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "GETX", "XHEAD", "get", ""} {
			for _, header := range []string{"", "eventual", "strong", "Eventual", "eventual,strong"} {
				for _, override := range []bool{false, true} {
					want := (suffix == "orders" || suffix == "_" || suffix == "A0_Z") &&
						(method == "GET" || method == "HEAD") && header == "eventual" && !override
					if admit("/rest/v1/"+suffix, method, header, override) != want {
						t.Fatalf("relation=%q method=%q consistency=%q override=%t want=%t", suffix, method, header, override, want)
					}
				}
			}
		}
	}
}

// Compare the configured regular expression with an independent byte-level
// grammar, including arbitrary path prefixes and malformed UTF-8.
func FuzzReadRelationInvariant(f *testing.F) {
	for _, p := range []string{"/rest/v1/a_012", "/rest/v1/rpc/buy", "/rest/v1/0", "/rest/v1/_", "/auth/v1/orders", "/rest/v1/%2F"} {
		f.Add(p)
	}
	admit := replicaAdmission(f)
	f.Fuzz(func(t *testing.T, path string) {
		name, ok := strings.CutPrefix(path, "/rest/v1/")
		want := ok && name != ""
		for i := 0; want && i < len(name); i++ {
			b := name[i]
			want = b == '_' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || i > 0 && '0' <= b && b <= '9'
		}
		if admit(path, "GET", "eventual", false) != want {
			t.Fatalf("path=%q want reader=%t", path, want)
		}
	})
}
