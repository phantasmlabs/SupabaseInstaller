package contracts

import (
	"errors"
	"time"
)

var ErrStaleConfigRevision = errors.New("stale config revision")
var ErrInvalidReconcileRevision = errors.New("invalid reconcile revision")

// DiagnosticVersionCompleteRedaction identifies persisted operational
// diagnostics written after every ProjectConfiguration SecretInput was
// included in redaction. Older cached diagnostics must never be replayed.
const DiagnosticVersionCompleteRedaction = 1

func SupportsDiagnosticVersion(version int) bool {
	return version == DiagnosticVersionCompleteRedaction
}

// ReconcileFailure preserves the runtime outcome without exposing rendered
// files or secret material through an API error.
type ReconcileFailure struct {
	Cause             error
	RollbackSucceeded bool
	// RuntimeChanged distinguishes failures before publication (render/stage/
	// validation) from failures after Docker/runtime side effects. Managers can
	// safely restore an admitted desired revision only for the former or after
	// a confirmed rollback.
	RuntimeChanged bool
	// RuntimeOutcomeUnknown distinguishes an unobservable runtime (for example,
	// Docker control-plane timeout) from a runtime proven unhealthy. Callers
	// must keep the operation recoverable and avoid speculative compensation.
	RuntimeOutcomeUnknown bool
	Response              ReconcileProjectResponse
}

func (e *ReconcileFailure) Error() string { return "runtime reconciliation failed" }
func (e *ReconcileFailure) Unwrap() error { return e.Cause }

type ReconcileProjectRequest struct {
	OperationID string `json:"operationId"`
	// Omission preserves the original standalone reconcile protocol. A fresh
	// request still needs independent evidence that the target is unused.
	InitializationMode InitializationMode `json:"initializationMode,omitempty"`
	// Reconcile is keyed by the durable operation ID. These fields remain
	// in-memory only so older callers compile while the wire contract no longer
	// carries the retired revision/fence protocol.
	IdempotencyKey   string               `json:"-"`
	ProjectID        string               `json:"projectId"`
	ProjectName      string               `json:"projectName"`
	Slug             string               `json:"slug"`
	ExpectedRevision int64                `json:"-"`
	NextRevision     int64                `json:"-"`
	APIPort          int                  `json:"apiPort"`
	Configuration    ProjectConfiguration `json:"configuration"`
	Secrets          ProjectSecrets       `json:"secrets"`
	RuntimeSecrets   map[string]string    `json:"runtimeSecrets,omitempty"`
	Fence            int64                `json:"-"`
	// ForceRecreate and PullImages are used only by the explicit official
	// runtime sync. A normal configuration update continues to recreate only
	// the services affected by its changed fields.
	ForceRecreate bool `json:"forceRecreate,omitempty"`
	PullImages    bool `json:"pullImages,omitempty"`
}

type ReconcileProjectResponse struct {
	OperationID           string    `json:"operationId"`
	ProjectID             string    `json:"projectId"`
	Revision              int64     `json:"revision"`
	EnabledServices       []string  `json:"enabledServices"`
	RecreatedServices     []string  `json:"recreatedServices"`
	RolledBack            bool      `json:"rolledBack"`
	RuntimeChanged        bool      `json:"runtimeChanged,omitempty"`
	RuntimeOutcomeUnknown bool      `json:"runtimeOutcomeUnknown,omitempty"`
	Error                 *APIError `json:"error,omitempty"`
	Diagnostic            string    `json:"diagnostic,omitempty"`
	DiagnosticVersion     int       `json:"diagnosticVersion,omitempty"`
}

// AuthKeysCandidate is private RPC material. It is intentionally separate
// from ProjectSecrets because the latter is also used by public contracts and
// its six auth-key fields are json:"-".
type AuthKeysCandidate struct {
	SupabasePublishableKey   string `json:"publishableKey"`
	SupabaseSecretKey        string `json:"secretKey"`
	AnonKeyAsymmetric        string `json:"anonKeyAsymmetric"`
	ServiceRoleKeyAsymmetric string `json:"serviceRoleKeyAsymmetric"`
	JWTKeys                  string `json:"jwtKeys"`
	JWTJWKS                  string `json:"jwtJwks"`
}

// AuthKeysReconcileRequest is the authenticated Manager/Provisioner-only
// envelope for candidate auth-key material. Legacy reconciliation input stays
// in Request; only the candidate fields are added by this envelope.
type AuthKeysReconcileRequest struct {
	Request   ReconcileProjectRequest `json:"request"`
	Candidate AuthKeysCandidate       `json:"candidate"`
}

// RotateDatabasePasswordRequest is a narrowly scoped sensitive RPC. The
// Provisioner receives values only over the authenticated private channel and
// never includes them in responses, logs, or operation events.
type RotateDatabasePasswordRequest struct {
	OperationKind        string               `json:"operationKind"`
	OperationID          string               `json:"operationId"`
	IdempotencyKey       string               `json:"idempotencyKey"`
	ProjectID            string               `json:"projectId"`
	ProjectName          string               `json:"projectName"`
	Slug                 string               `json:"slug"`
	ExpectedRevision     int64                `json:"expectedRevision"`
	NextRevision         int64                `json:"nextRevision"`
	OldPassword          string               `json:"oldPassword"`
	NewPassword          string               `json:"newPassword"`
	Configuration        ProjectConfiguration `json:"configuration"`
	Secrets              ProjectSecrets       `json:"secrets"`
	RuntimeSecrets       map[string]string    `json:"runtimeSecrets,omitempty"`
	Fence                int64                `json:"fence,omitempty"`
	OldRuntimeGeneration string               `json:"oldRuntimeGeneration,omitempty"`
	NewRuntimeGeneration string               `json:"newRuntimeGeneration,omitempty"`
}

type RotateDatabasePasswordResponse struct {
	OperationID           string    `json:"operationId"`
	ProjectID             string    `json:"projectId"`
	Revision              int64     `json:"revision"`
	RolledBack            bool      `json:"rolledBack"`
	RuntimeChanged        bool      `json:"runtimeChanged,omitempty"`
	RuntimeOutcomeUnknown bool      `json:"runtimeOutcomeUnknown,omitempty"`
	Error                 *APIError `json:"error,omitempty"`
	Diagnostic            string    `json:"diagnostic,omitempty"`
	DiagnosticVersion     int       `json:"diagnosticVersion,omitempty"`
}

// ConfirmDatabasePasswordRotation closes the durable rotation journal only
// after Manager has committed the encrypted secret.
type ConfirmDatabasePasswordRotationRequest struct {
	OperationID      string `json:"operationId"`
	IdempotencyKey   string `json:"idempotencyKey"`
	ProjectID        string `json:"projectId"`
	Slug             string `json:"slug"`
	ExpectedRevision int64  `json:"expectedRevision"`
	NextRevision     int64  `json:"nextRevision"`
	Fence            int64  `json:"fence,omitempty"`
}

type ProjectSecrets struct {
	DatabasePassword           string `json:"databasePassword"`
	JWTSecret                  string `json:"jwtSecret"`
	AnonKey                    string `json:"anonKey"`
	ServiceRoleKey             string `json:"serviceRoleKey"`
	DashboardPassword          string `json:"dashboardPassword"`
	SecretKeyBase              string `json:"secretKeyBase"`
	VaultEncryptionKey         string `json:"vaultEncryptionKey"`
	RealtimeDBEncryptionKey    string `json:"realtimeDbEncryptionKey"`
	LogflarePublicAccessToken  string `json:"logflarePublicAccessToken"`
	LogflarePrivateAccessToken string `json:"logflarePrivateAccessToken"`
	S3ProtocolAccessKeyID      string `json:"s3ProtocolAccessKeyId"`
	S3ProtocolAccessKeySecret  string `json:"s3ProtocolAccessKeySecret"`
	PoolerTenantID             string `json:"poolerTenantId"`
	SupabasePublishableKey     string `json:"-"`
	SupabaseSecretKey          string `json:"-"`
	AnonKeyAsymmetric          string `json:"-"`
	ServiceRoleKeyAsymmetric   string `json:"-"`
	JWTKeys                    string `json:"-"`
	JWTJWKS                    string `json:"-"`
}

type LifecycleAction string

const (
	LifecycleStart         LifecycleAction = "START"
	LifecycleStop          LifecycleAction = "STOP"
	LifecycleRestart       LifecycleAction = "RESTART"
	LifecycleDeleteRuntime LifecycleAction = "DELETE_RUNTIME"
	LifecycleDeleteData    LifecycleAction = "DELETE_DATA"
)

type LifecycleRequest struct {
	OperationID        string          `json:"operationId"`
	IdempotencyKey     string          `json:"idempotencyKey"`
	ProjectID          string          `json:"projectId"`
	ProjectName        string          `json:"projectName,omitempty"`
	Slug               string          `json:"slug"`
	Action             LifecycleAction `json:"action"`
	ConfirmProjectName string          `json:"confirmProjectName,omitempty"`
}

type InspectProjectRequest struct {
	ProjectID       string   `json:"projectId"`
	Slug            string   `json:"slug"`
	EnabledServices []string `json:"enabledServices"`
}

type ServiceState struct {
	Name   string       `json:"name"`
	Health HealthStatus `json:"health"`
	Status string       `json:"status"`
}

type InspectProjectResponse struct {
	ProjectID string         `json:"projectId"`
	Health    HealthStatus   `json:"health"`
	Services  []ServiceState `json:"services"`
	CheckedAt time.Time      `json:"checkedAt"`
}

// HostResources is a redacted, read-only snapshot used by the projects
// landing page. It contains capacity/usage values only; no runtime secrets or
// rendered project configuration crosses the provisioner boundary.
type HostResources struct {
	CPUPercent       float64   `json:"cpuPercent"`
	CPUCores         int       `json:"cpuCores"`
	MemoryUsedBytes  uint64    `json:"memoryUsedBytes"`
	MemoryTotalBytes uint64    `json:"memoryTotalBytes"`
	DiskUsedBytes    uint64    `json:"diskUsedBytes"`
	DiskTotalBytes   uint64    `json:"diskTotalBytes"`
	CollectedAt      time.Time `json:"collectedAt"`
}

// HostPortAvailability reports whether a TCP host port is currently free for
// a runtime container to publish. The provisioner checks Docker's host-side
// bindings because the Manager runs in a different network namespace.
type HostPortAvailability struct {
	Port      int  `json:"port"`
	Available bool `json:"available"`
}

type ErrorEnvelope struct {
	Error      APIError `json:"error"`
	Diagnostic string   `json:"diagnostic,omitempty"`
}

type APIError struct {
	Code          string            `json:"code"`
	Message       string            `json:"message"`
	CorrelationID string            `json:"correlationId,omitempty"`
	Fields        map[string]string `json:"fields,omitempty"`
}
