package contracts

import (
	"bytes"
	"encoding/json"
	"maps"
	"testing"
)

func TestHAReconnectReportCompatibility(t *testing.T) {
	var legacy HAPreflightReport
	if err := json.Unmarshal([]byte(`{"connections":{"steady":32},"domainLoss":[{"domain":"zone-a","poolMargin":0}]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.ReconnectPlan != nil || legacy.DomainLoss[0].PoolReconnect != nil {
		t.Fatal("legacy report claims to contain estimates")
	}
	raw, err := json.Marshal(legacy)
	if err != nil || bytes.Contains(raw, []byte("reconnectPlan")) || bytes.Contains(raw, []byte("poolReconnect")) {
		t.Fatal("rewrote a legacy report with estimates")
	}
	legacy.ReconnectPlan = &HAReconnectPlan{BackendPeak: 32}
	legacy.DomainLoss[0].PoolReconnect = &HAPoolReconnect{SurvivingCapacity: 4}
	raw, err = json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Reconnect map[string]int `json:"reconnectPlan"`
		Loss      []struct {
			Pool map[string]int `json:"poolReconnect"`
		} `json:"domainLoss"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || len(wire.Loss) != 1 ||
		!maps.Equal(wire.Reconnect, map[string]int{"backendPeak": 32, "backendBatch": 0, "backendWaves": 0, "poolPeak": 0}) ||
		!maps.Equal(wire.Loss[0].Pool, map[string]int{"survivingCapacity": 4, "overlapSlots": 0, "waves": 0}) {
		t.Fatal("wire format lost a calculated zero")
	}
	var decoded HAPreflightReport
	if err = json.Unmarshal(raw, &decoded); err != nil || decoded.ReconnectPlan == nil || *decoded.ReconnectPlan != *legacy.ReconnectPlan ||
		decoded.DomainLoss[0].PoolReconnect == nil || *decoded.DomainLoss[0].PoolReconnect != *legacy.DomainLoss[0].PoolReconnect {
		t.Fatal("lost estimates on round trip")
	}
}

func TestHAReconnectEstimatesCannotBeSuppliedByPlan(t *testing.T) {
	raw, err := json.Marshal(HAPreflightPlan{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeHAPreflightPlan(raw); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"reconnectPlan", "poolReconnect"} {
		input := append(bytes.Clone(raw[:len(raw)-1]), []byte(`,"`+field+`":{}}`)...)
		if _, err := DecodeHAPreflightPlan(input); err == nil {
			t.Fatalf("accepted report-only field %s", field)
		}
	}
}
