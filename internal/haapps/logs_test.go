package haapps

import (
	"supabase-manager/internal/contracts"
	"testing"
)

func TestAppLogCounts(t *testing.T) {
	var v contracts.HAAppLogs
	if countLogs([]byte("t [WARN] hello\nt {\"level\":\"ERROR\",\"message\":\"token\"}\nt info error\nt {\"severity\":\"warning\"}\n"), &v.Rest, nil) != nil || v.Rest != (contracts.HAAppLogCounts{Lines: 4, Errors: 1, Warnings: 2}) || !v.Valid(1, 1) {
		t.Fatal(v)
	}
	v.Functions.Lines = 51
	if v.Valid(1, 1) || !v.Valid(1, 2) {
		t.Fatal("unbounded count")
	}
	var b logBuffer
	if _, err := b.Write(make([]byte, 1<<20+1)); err == nil {
		t.Fatal("unbounded stream")
	}
}

func TestFunctionEventReceiptBound(t *testing.T) {
	var v contracts.HAAppLogs
	for i := 0; i <= contracts.MaxFunctionLogEvents; i++ {
		if err := countLogs([]byte("t {\"log_event_id\":\"private-id\",\"level\":\"error\"}\n"), &v.Functions, &v); err != nil {
			t.Fatal(err)
		}
	}
	if !v.Valid(1, 3) || !v.Truncated || len(v.Events) != 100 || v.Events[0] != v.Events[1] || v.Functions.Errors != 101 {
		t.Fatal("bad receipt")
	}
	v.Events[0] = "private-id"
	if v.Valid(1, 3) {
		t.Fatal("accepted raw identifier")
	}
}
