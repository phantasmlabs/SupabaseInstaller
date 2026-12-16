package nodeapi

import (
	"net/http/httptest"
	"testing"
)

func TestLoginReportReceiptAndInvalidInput(t *testing.T) {
	data := []byte(`{"days":[]}`)
	body := []byte(`{"systemId":"42"}`)
	v := HALoginReceipt(data, "a", nil, body)
	if v == HALoginReceipt(data, "b", nil, body) || v == HALoginReceipt(data, "a", nil, nil) || v == HALoginReceipt(nil, "a", nil, body) {
		t.Fatal("report receipt not bound")
	}
	w := httptest.NewRecorder()
	loginEndpoint(t.Context(), w, []byte(`{"sql":"SELECT 1"}`), t.TempDir(), "n", 1, "a", nil)
	if w.Code != 400 {
		t.Fatal("invalid input accepted")
	}
}
