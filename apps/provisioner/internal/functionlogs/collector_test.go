package functionlogs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

type collectorStore struct {
	mu          sync.Mutex
	records     []contracts.FunctionLogRecord
	insertErr   error
	maintainErr error
	maintained  chan struct{}
}

func TestCollectorCleanupRequiresLoopbackAndPublishesProjectScopedResults(t *testing.T) {
	ctx := context.Background()
	store := testStore(t, Options{SnapshotInterval: time.Hour})
	now := time.Now()
	if err := store.InsertBatch(ctx, []contracts.FunctionLogRecord{
		record("first", "selected", "demo", now, contracts.FunctionLogLevelInfo, "first"),
		record("second", "selected", "removed-function", now, contracts.FunctionLogLevelInfo, "second"),
		record("third", "other", "demo", now, contracts.FunctionLogLevelInfo, "retain this"),
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(store.snapshotPath)
	abandoned := filepath.Join(dir, ".function-logs-read-12345.db")
	retained := filepath.Join(dir, "health.json")
	for _, path := range []string{abandoned, retained} {
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	handler := NewCollectorHandler(&Collector{projectID: "selected", store: store, logger: slog.Default()})
	request := httptest.NewRequest(http.MethodPost, "/internal/v1/cleanup", nil)
	request.Header.Set("X-Forwarded-For", "127.0.0.1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("remote cleanup status = %d", response.Code)
	}

	request.RemoteAddr = "127.0.0.1:1234"
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var result contracts.FunctionLogCleanupResult
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil || response.Code != http.StatusOK || result.DeletedLogs != 2 || result.DeletedSnapshotFiles != 1 {
		t.Fatalf("cleanup status = %d, result = %+v, error = %v", response.Code, result, err)
	}
	if _, err := os.Stat(abandoned); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned file remains: %v", err)
	}
	if _, err := os.Stat(retained); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReader(store.snapshotPath, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	for _, want := range []struct {
		project, function string
		count             int
	}{{"selected", "demo", 0}, {"selected", "removed-function", 0}, {"other", "demo", 1}} {
		page, err := reader.Query(ctx, want.project, want.function, contracts.FunctionLogQuery{Limit: 10})
		if err != nil || len(page.Logs) != want.count {
			t.Fatalf("query %s/%s has %d records, want %d (error %v)", want.project, want.function, len(page.Logs), want.count, err)
		}
	}
	if err := store.InsertBatch(ctx, []contracts.FunctionLogRecord{record("new", "selected", "demo", now, contracts.FunctionLogLevelInfo, "new")}); err != nil {
		t.Fatal(err)
	}
}

func (s *collectorStore) InsertBatch(_ context.Context, records []contracts.FunctionLogRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, records...)
	return s.insertErr
}

func (s *collectorStore) Maintain(context.Context) error {
	if s.maintained != nil {
		select {
		case s.maintained <- struct{}{}:
		default:
		}
	}
	return s.maintainErr
}

func newCollectorTest(t *testing.T, store *collectorStore, logOutput *bytes.Buffer, interval time.Duration) (*Collector, http.Handler) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "hello"), 0o700); err != nil {
		t.Fatal(err)
	}
	collector, err := NewCollector(CollectorOptions{
		ProjectID: "project", Store: store, Redactor: &Redactor{}, FunctionsRoot: root,
		Logger: slog.New(slog.NewTextHandler(logOutput, nil)), Now: func() time.Time { return time.Unix(200, 0).UTC() },
		MaintenanceInterval: interval,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = collector.Close() })
	return collector, NewCollectorHandler(collector)
}

func validBatch() contracts.FunctionLogBatch {
	return contracts.FunctionLogBatch{Version: 1, ProjectID: "project", Events: []contracts.EdgeRuntimeEvent{{
		Version: 1, EventID: "event-1", FunctionName: "hello", ExecutionID: "exec-1", EventType: "Log",
		Message: "hello", Timestamp: time.Unix(100, 0).UTC(), Level: contracts.FunctionLogLevelInfo,
	}}}
}

func requestBatch(t *testing.T, handler http.Handler, batch any, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/events", bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func TestCollectorAcceptsValidAndDuplicateBatches(t *testing.T) {
	store, logs := &collectorStore{}, &bytes.Buffer{}
	collector, handler := newCollectorTest(t, store, logs, time.Hour)
	for range 2 {
		if got := requestBatch(t, handler, validBatch(), "application/json").Code; got != http.StatusNoContent {
			t.Fatalf("status = %d", got)
		}
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.records) != 2 || store.records[0].IngestedAt != time.Unix(200, 0).UTC() {
		t.Fatalf("records = %+v", store.records)
	}
	if health := collector.Health(); health.Status != "healthy" || health.Dropped != 0 || health.Rejected != 0 {
		t.Fatalf("health = %+v", health)
	}
}

func TestCollectorAcceptsIdempotentAdapterHealthReports(t *testing.T) {
	collector, handler := newCollectorTest(t, &collectorStore{}, &bytes.Buffer{}, time.Hour)
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/status", strings.NewReader(`{"version":1,"reportId":"session-1-7","status":"dropped","count":7}`))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusNoContent {
			t.Fatalf("status=%d", response.Code)
		}
	}
	if health := collector.Health(); health.Status != "dropped" || health.Dropped != 7 {
		t.Fatalf("health=%+v", health)
	}
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/status", strings.NewReader(`{"version":1,"reportId":"session-1-incompatible","status":"incompatible","count":1}`))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusNoContent || collector.Health().Status != "incompatible" {
		t.Fatalf("response/health=%d/%+v", response.Code, collector.Health())
	}
}

func TestCollectorRejectsBadRequestsAndCountsEvents(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(*contracts.FunctionLogBatch)
		contentType string
		want        int
		rejected    uint64
		status      string
	}{
		{"content type", func(*contracts.FunctionLogBatch) {}, "text/plain", 400, 1, "healthy"},
		{"batch version", func(b *contracts.FunctionLogBatch) { b.Version = 2 }, "application/json", 422, 1, "incompatible"},
		{"project", func(b *contracts.FunctionLogBatch) { b.ProjectID = "other" }, "application/json", 400, 1, "healthy"},
		{"no events", func(b *contracts.FunctionLogBatch) { b.Events = nil }, "application/json", 400, 1, "healthy"},
		{"event version", func(b *contracts.FunctionLogBatch) { b.Events[0].Version = 2 }, "application/json", 422, 1, "incompatible"},
		{"event id", func(b *contracts.FunctionLogBatch) { b.Events[0].EventID = "" }, "application/json", 400, 1, "healthy"},
		{"execution id", func(b *contracts.FunctionLogBatch) { b.Events[0].ExecutionID = "" }, "application/json", 400, 1, "healthy"},
		{"timestamp", func(b *contracts.FunctionLogBatch) { b.Events[0].Timestamp = time.Time{} }, "application/json", 400, 1, "healthy"},
		{"level", func(b *contracts.FunctionLogBatch) { b.Events[0].Level = "fatal" }, "application/json", 400, 1, "healthy"},
		{"event type", func(b *contracts.FunctionLogBatch) { b.Events[0].EventType = "Exit" }, "application/json", 400, 1, "healthy"},
		{"invalid function", func(b *contracts.FunctionLogBatch) { b.Events[0].FunctionName = "../hello" }, "application/json", 400, 1, "healthy"},
		{"unknown function", func(b *contracts.FunctionLogBatch) { b.Events[0].FunctionName = "missing" }, "application/json", 400, 1, "healthy"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			collector, handler := newCollectorTest(t, &collectorStore{}, &bytes.Buffer{}, time.Hour)
			batch := validBatch()
			test.mutate(&batch)
			if got := requestBatch(t, handler, batch, test.contentType).Code; got != test.want {
				t.Fatalf("status = %d, want %d", got, test.want)
			}
			health := collector.Health()
			if health.Rejected != test.rejected || health.Status != test.status {
				t.Fatalf("health = %+v", health)
			}
		})
	}
}

func TestCollectorRejectsMalformedUnknownTrailingOversizedAndTooMany(t *testing.T) {
	collector, handler := newCollectorTest(t, &collectorStore{}, &bytes.Buffer{}, time.Hour)
	for _, body := range []string{"{", `{"version":1,"projectId":"project","events":[],"extra":true}`, `{"version":1,"projectId":"project","events":[]} {}`} {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/events", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != 400 {
			t.Fatalf("body %q status = %d", body, response.Code)
		}
	}
	tooMany := validBatch()
	tooMany.Events = make([]contracts.EdgeRuntimeEvent, 101)
	if got := requestBatch(t, handler, tooMany, "application/json").Code; got != http.StatusRequestEntityTooLarge {
		t.Fatalf("too many status = %d", got)
	}
	big := `{"version":1,"projectId":"project","events":[],"padding":"` + strings.Repeat("x", 1<<20) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/events", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status = %d", response.Code)
	}
	if collector.Health().Rejected != 105 {
		t.Fatalf("health = %+v", collector.Health())
	}
}

func TestCollectorReturnsPayloadTooLargeForOversizedTrailingWhitespace(t *testing.T) {
	_, handler := newCollectorTest(t, &collectorStore{}, &bytes.Buffer{}, time.Hour)
	body, err := json.Marshal(validBatch())
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, bytes.Repeat([]byte(" "), maxCollectorBody+1-len(body))...)
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestCollectorRejectsDuplicateSemanticJSONKeys(t *testing.T) {
	event := `{"version":1,"eventId":"event-1","functionName":"hello","executionId":"exec-1","eventType":"Log","message":"hello","timestamp":"1970-01-01T00:01:40Z","level":"info"}`
	tests := map[string]string{
		"batch version":       `{"version":1,"version":1,"projectId":"project","events":[` + event + `]}`,
		"batch project":       `{"version":1,"projectId":"project","projectId":"project","events":[` + event + `]}`,
		"event function name": `{"version":1,"projectId":"project","events":[{"version":1,"eventId":"event-1","functionName":"hello","functionName":"hello","executionId":"exec-1","eventType":"Log","message":"hello","timestamp":"1970-01-01T00:01:40Z","level":"info"}]}`,
		"event ID":            `{"version":1,"projectId":"project","events":[{"version":1,"eventId":"event-1","eventId":"event-1","functionName":"hello","executionId":"exec-1","eventType":"Log","message":"hello","timestamp":"1970-01-01T00:01:40Z","level":"info"}]}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			store := &collectorStore{}
			_, handler := newCollectorTest(t, store, &bytes.Buffer{}, time.Hour)
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/events", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusBadRequest)
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			if len(store.records) != 0 {
				t.Fatalf("stored records = %+v", store.records)
			}
		})
	}
}

func TestCollectorRedactsBeforeCallingStore(t *testing.T) {
	for _, insertErr := range []error{nil, errors.New("store unavailable")} {
		store := &collectorStore{insertErr: insertErr}
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "hello"), 0o700); err != nil {
			t.Fatal(err)
		}
		collector, err := NewCollector(CollectorOptions{
			ProjectID: "project", Store: store, Redactor: &Redactor{known: []string{"private-sentinel"}},
			FunctionsRoot: root, Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		batch := validBatch()
		batch.Events[0].Message = "token private-sentinel"
		requestBatch(t, NewCollectorHandler(collector), batch, "application/json")
		_ = collector.Close()
		store.mu.Lock()
		if len(store.records) != 1 || strings.Contains(store.records[0].Message, "private-sentinel") || !strings.Contains(store.records[0].Message, "[REDACTED]") {
			t.Fatalf("records = %+v", store.records)
		}
		store.mu.Unlock()
	}
}

func TestCollectorHealthCountersSaturate(t *testing.T) {
	collector, _ := newCollectorTest(t, &collectorStore{}, &bytes.Buffer{}, time.Hour)
	collector.healthMu.Lock()
	collector.health.Rejected = math.MaxUint64 - 1
	collector.health.Dropped = math.MaxUint64 - 1
	collector.healthMu.Unlock()
	collector.reject(10, false)
	collector.storageFailure(10, false)
	collector.storageFailure(1, true)
	health := collector.Health()
	if health.Rejected != math.MaxUint64 || health.Dropped != math.MaxUint64 {
		t.Fatalf("health = %+v", health)
	}
}

func TestCollectorStorageFailureIsSafeAndLive(t *testing.T) {
	secret := "collector-secret"
	store, output := &collectorStore{insertErr: errors.New("/private/secret/path " + secret)}, &bytes.Buffer{}
	collector, handler := newCollectorTest(t, store, output, time.Hour)
	batch := validBatch()
	batch.Events[0].Message = "payload " + secret
	if got := requestBatch(t, handler, batch, "application/json").Code; got != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", got)
	}
	health := collector.Health()
	if health.Status != "dropped" || health.Dropped != 1 || strings.Contains(health.Detail, secret) || strings.Contains(health.Detail, "/private") {
		t.Fatalf("health = %+v", health)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/live", nil))
	if response.Code != 200 {
		t.Fatalf("live status = %d", response.Code)
	}
	logged := output.String()
	if strings.Contains(logged, secret) || strings.Contains(logged, batch.Events[0].Message) || strings.Contains(logged, "event-1") {
		t.Fatalf("unsafe logs: %s", logged)
	}
}

func TestCollectorConstructionRejectsUnsafeFunctionsRoots(t *testing.T) {
	if _, err := NewCollector(CollectorOptions{ProjectID: "", Store: &collectorStore{}, Redactor: &Redactor{}, FunctionsRoot: t.TempDir()}); err == nil {
		t.Fatal("expected project validation")
	}
	root := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: &collectorStore{}, Redactor: &Redactor{}, FunctionsRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	batch := validBatch()
	batch.Events[0].FunctionName = "linked"
	if got := requestBatch(t, NewCollectorHandler(collector), batch, "application/json").Code; got != 400 {
		t.Fatalf("symlink status = %d", got)
	}
}

func TestCollectorRejectsReplacedFunctionsRoot(t *testing.T) {
	configuredRoot := filepath.Join(t.TempDir(), "functions")
	if err := os.Mkdir(configuredRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(configuredRoot, "hello"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := &collectorStore{}
	collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: store, Redactor: &Redactor{}, FunctionsRoot: configuredRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	originalRoot := configuredRoot + "-original"
	if err := os.Rename(configuredRoot, originalRoot); err != nil {
		t.Fatal(err)
	}
	externalRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(externalRoot, "hello"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalRoot, configuredRoot); err != nil {
		t.Fatal(err)
	}
	if got := requestBatch(t, NewCollectorHandler(collector), validBatch(), "application/json").Code; got != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", got, http.StatusBadRequest)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.records) != 0 {
		t.Fatalf("stored records = %+v", store.records)
	}
}

func TestCollectorRejectsOrdinaryDirectoryReplacingFunctionsRoot(t *testing.T) {
	configuredRoot := filepath.Join(t.TempDir(), "functions")
	if err := os.Mkdir(configuredRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(configuredRoot, "hello"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := &collectorStore{}
	collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: store, Redactor: &Redactor{}, FunctionsRoot: configuredRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	if err := os.Rename(configuredRoot, configuredRoot+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(configuredRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(configuredRoot, "hello"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := requestBatch(t, NewCollectorHandler(collector), validBatch(), "application/json").Code; got != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", got, http.StatusBadRequest)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.records) != 0 {
		t.Fatalf("stored records = %+v", store.records)
	}
}

func TestCollectorRunsAndStopsPeriodicMaintenance(t *testing.T) {
	maintained := make(chan struct{}, 2)
	store := &collectorStore{maintained: maintained}
	collector, _ := newCollectorTest(t, store, &bytes.Buffer{}, 5*time.Millisecond)
	select {
	case <-maintained:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not run")
	}
	if err := collector.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-maintained:
		t.Fatal("maintenance ran after close")
	case <-time.After(20 * time.Millisecond):
	}
}

func TestCollectorMaintenanceFailureDoesNotCountDroppedEvents(t *testing.T) {
	maintained := make(chan struct{}, 1)
	store := &collectorStore{maintainErr: errors.New("maintenance failed"), maintained: maintained}
	collector, _ := newCollectorTest(t, store, &bytes.Buffer{}, 5*time.Millisecond)
	collector.healthMu.Lock()
	collector.health.Dropped = 7
	collector.healthMu.Unlock()
	select {
	case <-maintained:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not run")
	}
	deadline := time.Now().Add(time.Second)
	for collector.Health().Status != "storage_error" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	health := collector.Health()
	if health.Status != "storage_error" || health.Detail != "function log storage unavailable" || health.Dropped != 7 {
		t.Fatalf("health = %+v", health)
	}
}

func TestCollectorRestartPreservesCountersAndDroppedEvidence(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "hello"), 0o700); err != nil {
		t.Fatal(err)
	}
	healthPath := filepath.Join(t.TempDir(), "health.json")
	now := time.Now().UTC()
	if err := WriteHealthSnapshot(healthPath, contracts.FunctionLogHealth{Status: "storage_error", Dropped: 4, Rejected: 7}, now); err != nil {
		t.Fatal(err)
	}
	collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: &collectorStore{}, Redactor: &Redactor{}, FunctionsRoot: root, HealthPath: healthPath, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	health := collector.Health()
	if health.Dropped != 4 || health.Rejected != 7 || health.Status != "dropped" {
		t.Fatalf("health = %#v", health)
	}
}

func TestCollectorRestartDeduplicatesPersistedAdapterReport(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "hello"), 0o700); err != nil {
		t.Fatal(err)
	}
	healthPath := filepath.Join(t.TempDir(), "health.json")
	newOne := func() (*Collector, http.Handler) {
		collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: &collectorStore{}, Redactor: &Redactor{}, FunctionsRoot: root, HealthPath: healthPath})
		if err != nil {
			t.Fatal(err)
		}
		return collector, NewCollectorHandler(collector)
	}
	report := func(handler http.Handler, id string, count int) {
		body := fmt.Sprintf(`{"version":1,"reportId":%q,"status":"dropped","count":%d}`, id, count)
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/status", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusNoContent {
			t.Fatalf("report %s status=%d", id, response.Code)
		}
	}
	first, handler := newOne()
	report(handler, "same-report", 7)
	_ = first.Close()
	second, handler := newOne()
	defer second.Close()
	report(handler, "same-report", 7)
	if got := second.Health().Dropped; got != 7 {
		t.Fatalf("duplicate after restart counted: %d", got)
	}
	report(handler, "different-report", 3)
	if got := second.Health().Dropped; got != 10 {
		t.Fatalf("different report not counted: %d", got)
	}
}

func TestPersistedAdapterReportDeduplicationIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health.json")
	ids := make([]string, 2048)
	for i := range ids {
		ids[i] = fmt.Sprintf("report-%04d", i)
	}
	if err := writeHealthSnapshotState(path, contracts.FunctionLogHealth{Status: "dropped", Dropped: 2048}, ids, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, restored, valid, err := readHealthSnapshotStateForRestart(path, time.Now())
	if err != nil || !valid || len(restored) != 2048 || restored[0] != "report-0000" {
		t.Fatalf("restored=%d valid=%v err=%v", len(restored), valid, err)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "hello"), 0o700); err != nil {
		t.Fatal(err)
	}
	collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: &collectorStore{}, Redactor: &Redactor{}, FunctionsRoot: root, HealthPath: path})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewCollectorHandler(collector)
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/status", strings.NewReader(`{"version":1,"reportId":"report-2048","status":"dropped","count":1}`))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusNoContent {
		t.Fatalf("status=%d", response.Code)
	}
	if err := collector.Close(); err != nil {
		t.Fatal(err)
	}
	_, restored, valid, err = readHealthSnapshotStateForRestart(path, time.Now())
	if err != nil || !valid || len(restored) != 2048 || restored[0] != "report-0001" || restored[2047] != "report-2048" {
		t.Fatalf("bounded restored=%v valid=%v err=%v", restored[:min(2, len(restored))], valid, err)
	}
}

type blockingMaintenanceStore struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (*blockingMaintenanceStore) InsertBatch(context.Context, []contracts.FunctionLogRecord) error {
	return nil
}
func (s *blockingMaintenanceStore) Maintain(context.Context) error {
	s.once.Do(func() { close(s.started) })
	<-s.release
	return nil
}

func TestCollectorCloseContextReturnsDeadlineWhenMaintenanceIgnoresContext(t *testing.T) {
	root := t.TempDir()
	_ = os.Mkdir(filepath.Join(root, "hello"), 0o700)
	store := &blockingMaintenanceStore{started: make(chan struct{}), release: make(chan struct{})}
	collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: store, Redactor: &Redactor{}, FunctionsRoot: root, MaintenanceInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := collector.CloseContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CloseContext error=%v", err)
	}
	close(store.release)
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := collector.CloseContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCollectorRestartRestoresCountersFromStaleSnapshot(t *testing.T) {
	root := t.TempDir()
	_ = os.Mkdir(filepath.Join(root, "hello"), 0o700)
	healthPath := filepath.Join(t.TempDir(), "health.json")
	now := time.Now().UTC()
	if err := WriteHealthSnapshot(healthPath, contracts.FunctionLogHealth{Status: "healthy", Dropped: 5, Rejected: 9}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: &collectorStore{}, Redactor: &Redactor{}, FunctionsRoot: root, HealthPath: healthPath, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	if health := collector.Health(); health.Dropped != 5 || health.Rejected != 9 || health.Status != "dropped" {
		t.Fatalf("health=%#v", health)
	}
}

func TestCollectorInitialHealthPersistenceFailureIsReturned(t *testing.T) {
	root := t.TempDir()
	_ = os.Mkdir(filepath.Join(root, "hello"), 0o700)
	if _, err := NewCollector(CollectorOptions{ProjectID: "project", Store: &collectorStore{}, Redactor: &Redactor{}, FunctionsRoot: root, HealthPath: filepath.Join(t.TempDir(), "missing", "health.json")}); err == nil {
		t.Fatal("NewCollector succeeded")
	}
}

func TestCollectorLaterHealthPersistenceFailureSetsSafeStorageError(t *testing.T) {
	root := t.TempDir()
	_ = os.Mkdir(filepath.Join(root, "hello"), 0o700)
	healthDir := t.TempDir()
	var logs bytes.Buffer
	collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: &collectorStore{}, Redactor: &Redactor{}, FunctionsRoot: root, HealthPath: filepath.Join(healthDir, "health.json"), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	if err := os.RemoveAll(healthDir); err != nil {
		t.Fatal(err)
	}
	collector.reject(1, false)
	if health := collector.Health(); health.Status != "storage_error" || strings.Contains(health.Detail, healthDir) {
		t.Fatalf("health=%#v", health)
	}
	if strings.Contains(logs.String(), healthDir) || !strings.Contains(logs.String(), "health persistence failed") {
		t.Fatalf("logs=%q", logs.String())
	}
}

type snapshotStateStore struct {
	collectorStore
	healthy atomic.Bool
}

func (s *snapshotStateStore) SnapshotHealthy() bool { return s.healthy.Load() }

func TestCollectorSnapshotFailureHealthRecoversWithoutDroppedEvents(t *testing.T) {
	root := t.TempDir()
	_ = os.Mkdir(filepath.Join(root, "hello"), 0o700)
	store := &snapshotStateStore{}
	store.healthy.Store(false)
	collector, err := NewCollector(CollectorOptions{ProjectID: "project", Store: store, Redactor: &Redactor{}, FunctionsRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	collector.syncSnapshotHealth()
	if health := collector.Health(); health.Status != "storage_error" || health.Dropped != 0 {
		t.Fatalf("failed health=%#v", health)
	}
	store.healthy.Store(true)
	collector.syncSnapshotHealth()
	if health := collector.Health(); health.Status != "healthy" || health.Dropped != 0 {
		t.Fatalf("recovered health=%#v", health)
	}
}

func TestCollectorRecoversCompatibilityAfterSuccessfulIngest(t *testing.T) {
	for _, dropped := range []uint64{0, 3} {
		t.Run(fmt.Sprint(dropped), func(t *testing.T) {
			collector, handler := newCollectorTest(t, &collectorStore{}, &bytes.Buffer{}, time.Hour)
			collector.healthMu.Lock()
			collector.health = contracts.FunctionLogHealth{Status: "incompatible", Dropped: dropped, Rejected: 2}
			collector.healthMu.Unlock()
			if got := requestBatch(t, handler, validBatch(), "application/json").Code; got != http.StatusNoContent {
				t.Fatal(got)
			}
			want := "healthy"
			if dropped > 0 {
				want = "dropped"
			}
			if got := collector.Health(); got.Status != want || got.Rejected != 2 || got.Dropped != dropped {
				t.Fatalf("health = %+v", got)
			}
		})
	}
}

// A runtime update preserves health.json. Opening the logs page must not be
// mistaken for a function invocation: only a valid stored callback proves recovery.
func TestCollectorRestartRecoversPersistedIncompatibilityOnFirstEvent(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "hello"), 0o700); err != nil {
		t.Fatal(err)
	}
	healthPath := filepath.Join(t.TempDir(), "health.json")
	now := time.Now().UTC()
	reports := []string{"old-runtime-incompatible"}
	if err := writeHealthSnapshotState(healthPath, contracts.FunctionLogHealth{Status: "incompatible"}, reports, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	collector, err := NewCollector(CollectorOptions{
		ProjectID: "project", Store: &collectorStore{}, Redactor: &Redactor{},
		FunctionsRoot: root, HealthPath: healthPath, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	handler := NewCollectorHandler(collector)
	if got := collector.Health().Status; got != "incompatible" {
		t.Fatalf("before callback = %s", got)
	}
	bad := validBatch()
	bad.Events[0].FunctionName = "not-deployed"
	if got := requestBatch(t, handler, bad, "application/json").Code; got != http.StatusBadRequest {
		t.Fatal(got)
	}
	if got := collector.Health().Status; got != "incompatible" {
		t.Fatalf("invalid callback cleared failure: %s", got)
	}
	if got := requestBatch(t, handler, validBatch(), "application/json").Code; got != http.StatusNoContent {
		t.Fatal(got)
	}
	persisted, ids, valid, err := readHealthSnapshotStateForRestart(healthPath, now)
	if err != nil || !valid || persisted.Status != "healthy" || persisted.Rejected != 1 || len(ids) != 1 || ids[0] != reports[0] {
		t.Fatalf("persisted recovery = %+v, reports=%v, valid=%v, err=%v", persisted, ids, valid, err)
	}
}
