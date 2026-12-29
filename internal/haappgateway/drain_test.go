package haappgateway

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestDrainOnlyOnNewSeatBootstrap(t *testing.T) {
	q := gatewayRequest(t)
	legacy, err := plan(q)
	if err != nil {
		t.Fatal(err)
	}
	q.PerSeat = true
	g, err := plan(q)
	if err != nil {
		t.Fatal(err)
	}
	if !g.acceptsArgs(legacy.args) || !g.acceptsArgs(g.args) || g.acceptsArgs(nil) || legacy.acceptsArgs(g.args) {
		t.Fatal("gateway identity changed")
	}
	if strings.Contains(legacy.args[len(legacy.args)-1], `"admin"`) {
		t.Fatal("admin on old bootstrap")
	}
	var config struct {
		Admin struct {
			Address struct {
				Socket map[string]any `json:"socket_address"`
			}
		}
	}
	if err := json.Unmarshal([]byte(g.args[len(g.args)-1]), &config); err != nil {
		t.Fatal(err)
	}
	addr := config.Admin.Address.Socket
	if addr["address"] != "127.0.0.1" || addr["port_value"] != float64(9901) {
		t.Fatal("admin exposed")
	}
}

func TestGatewayStopRequiresEvidenceOfDrain(t *testing.T) {
	q := stopping(gatewayRequest(t))
	q.PerSeat = true
	g, err := plan(q)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("3", 64)
	for _, tc := range []struct {
		mode string
		want []string
	}{
		{"legacy", []string{"stop", "rm"}},
		{"closed", []string{"rm"}},
		{"denied", []string{"begin"}},
		{"malformed", []string{"begin", "probe"}},
		{"timeout", []string{"begin", "probe"}},
		{"success", []string{"begin", "probe", "stop", "rm"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := container{ID: id, Name: "/" + g.name, Args: g.args, Path: entry}
			c.Config.Labels = map[string]string{owner: g.label}
			c.State.Running = tc.mode != "closed"
			if tc.mode == "legacy" {
				c.Args = g.legacyArgs
			}
			var ops []string
			err := apply(ctx, q, func(_ context.Context, args ...string) ([]byte, error) {
				switch args[1] {
				case "ls":
					return []byte(id), nil
				case "inspect":
					return json.Marshal(c)
				case "exec":
					if args[2] != id {
						t.Fatal("unexpected target")
					}
					switch args[len(args)-1] {
					case beginDrain:
						ops = append(ops, "begin")
						if tc.mode == "denied" {
							return nil, errors.New("admin unavailable")
						}
						return nil, nil
					case checkDrain:
						ops = append(ops, "probe")
						if tc.mode == "malformed" {
							return []byte(""), nil
						}
						if tc.mode == "timeout" {
							cancel()
							return []byte("busy\n"), nil
						}
						return []byte("drained\n"), nil
					}
				case "stop", "rm":
					if args[len(args)-1] != id {
						t.Fatal("unexpected target")
					}
					ops = append(ops, args[1])
					return nil, nil
				}
				t.Fatal("unexpected command")
				return nil, nil
			})
			if !slices.Equal(ops, tc.want) || (err == nil) != slices.Contains(tc.want, "rm") {
				t.Fatal("unexpected shutdown", ops, err)
			}
		})
	}
}
