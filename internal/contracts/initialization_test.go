package contracts

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestReconcileInitializationProtocol(t *testing.T) {
	legacy, err := json.Marshal(ReconcileProjectRequest{})
	if err != nil || bytes.Contains(legacy, []byte("initializationMode")) {
		t.Fatalf("legacy request changed: %s, %v", legacy, err)
	}
	for _, mode := range []InitializationMode{"", InitializationFresh, InitializationRestore, InitializationStandbyClone, InitializationRejoin, "experimental"} {
		data, err := json.Marshal(ReconcileProjectRequest{InitializationMode: mode})
		if err != nil {
			t.Fatal(err)
		}
		var request ReconcileProjectRequest
		if err := json.Unmarshal(data, &request); err != nil || request.InitializationMode != mode {
			t.Fatalf("round trip %q: mode=%q, err=%v", mode, request.InitializationMode, err)
		}
		if (mode == "" || mode == "fresh") != (request.InitializationMode.Validate() == nil) {
			t.Errorf("unexpected validation result for mode %q", mode)
		}
	}
	for _, invalid := range []string{`""`, "null", "0", "true", "{}"} {
		if err := json.Unmarshal([]byte(`{"initializationMode":`+invalid+`}`), &ReconcileProjectRequest{}); err == nil {
			t.Errorf("accepted invalid initializationMode %s", invalid)
		}
	}
	if err := json.Unmarshal([]byte(`{"initializationMode":"restore","initializationMode":"fresh"}`), &ReconcileProjectRequest{}); err == nil {
		t.Fatal("a duplicate mode overrode restore with fresh")
	}
}
