package contracts

import (
	"encoding/json"
	"errors"
	"reflect"
	"time"
)

// HAPreflightPlan is an untrusted, read-only simulation. It is deliberately
// separate from ProjectDraft and cannot express an install or a redirect.
type HAPreflightPlan struct {
	Mode            DeploymentMode  `json:"mode"`
	Members         [3]HASeat       `json:"members"`
	Ingress         HAIngress       `json:"ingress"`
	Replication     string          `json:"replication"`
	RequireZeroLoss bool            `json:"requireZeroLoss"`
	AllowWritePause bool            `json:"allowWritePause"`
	Storage         string          `json:"storage"`
	SourceProjectID string          `json:"sourceProjectId"`
	RecoveryPointID string          `json:"recoveryPointId"`
	Services        []HAServicePlan `json:"services"`
	Budget          HABudget        `json:"budget"`
}

type HASeat struct {
	NodeID     string `json:"nodeId"`
	Generation int64  `json:"generation"`
	HTTP       bool   `json:"http"`
	SQL        bool   `json:"sql"`
	Writer     bool   `json:"writer"`
}

type HAIngress struct {
	HTTPHost        string `json:"httpHost"`
	SQLHost         string `json:"sqlHost"`
	WriterHost      string `json:"writerHost"`
	HTTPPort        int    `json:"httpPort"`
	SessionPort     int    `json:"sessionPort"`
	TransactionPort int    `json:"transactionPort"`
	WriterPort      int    `json:"writerPort"`
	TLS             string `json:"tls"`
	Applications    string `json:"applications"`
	Management      string `json:"management"`
	Session         string `json:"session"`
	Transaction     string `json:"transaction"`
	Direct          string `json:"direct"`
}

type HAServicePlan struct {
	Name         string `json:"name"`
	Replicas     [3]int `json:"replicas"`
	MinimumReady int    `json:"minimumReady"`
	Surge        int    `json:"surge"`
	Path         string `json:"path"`
	Pool         int    `json:"pool"`
}

type HABudget struct {
	MaxConnections  int `json:"maxConnections"`
	PoolerInternal  int `json:"poolerInternal"`
	PoolerClients   int `json:"poolerClients"`
	ExternalClients int `json:"externalClients"`
	Realtime        int `json:"realtime"`
	OtherDirect     int `json:"otherDirect"`
	DirectClients   int `json:"directClients"`
	Reconnect       int `json:"reconnect"`
	Operations      int `json:"operations"`
	FreeCores       int `json:"freeCores"`
	FreeMemoryGiB   int `json:"freeMemoryGiB"`
	FreeDiskGiB     int `json:"freeDiskGiB"`
}

// Every input member is mandatory, including booleans, zeroes and empty
// placeholders. Require the exact JSON shape in any key order. This catches
// nulls, case aliases and truncated or overlong fixed arrays that encoding/json
// otherwise accepts. The HTTP handler bounds the body before decoding.
func DecodeHAPreflightPlan(data []byte) (HAPreflightPlan, error) {
	var plan HAPreflightPlan
	var supplied, canonical any
	invalid := errors.New("invalid HA preflight plan")
	if rejectDuplicateJSONKeys(data) != nil || json.Unmarshal(data, &plan) != nil || json.Unmarshal(data, &supplied) != nil {
		return HAPreflightPlan{}, invalid
	}
	raw, err := json.Marshal(plan)
	if err != nil || json.Unmarshal(raw, &canonical) != nil || !reflect.DeepEqual(supplied, canonical) {
		return HAPreflightPlan{}, invalid
	}
	return plan, nil
}

type HAInventory struct {
	AppServices []string          `json:"appServices,omitempty"`
	Nodes       []HAInventoryNode `json:"nodes"`
	Sources     []HASource        `json:"sources"`
	MinPort     int               `json:"minPort"`
	MaxPort     int               `json:"maxPort"`
	Example     HAPreflightPlan   `json:"example"`
}

type HAInventoryNode struct {
	ID                string    `json:"id"`
	Generation        int64     `json:"generation"`
	FailureDomain     string    `json:"failureDomain"`
	Online            bool      `json:"online"`
	State             string    `json:"state"`
	CapabilityVersion int       `json:"capabilityVersion"`
	Capabilities      []string  `json:"capabilities"`
	LastSeen          time.Time `json:"lastSeen,omitzero"`
}

type HASource struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	Revision int64  `json:"revision"`
}

type HAProblem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// HASeatCapacity attributes only steady service demand. Surge and external
// clients have no fixed placement and remain in the global report.
type HASeatCapacity struct {
	Seat         string       `json:"seat"`
	NodeID       string       `json:"nodeId"`
	Usable       bool         `json:"usable"`
	Replicas     int          `json:"replicas"`
	Backend      int          `json:"backend"`
	PoolClients  int          `json:"poolClients"`
	PoolCapacity int          `json:"poolCapacity"`
	Resources    *HASeatSpare `json:"resources,omitempty"`
}
type HASeatSpare struct {
	CPUMilliSpare  int64 `json:"cpuMilliSpare"`
	MemoryMiBSpare int64 `json:"memoryMiBSpare"`
	DiskGiBSpare   int64 `json:"diskGiBSpare"`
}

type HAPreflightReport struct {
	CapacityBySeat    []HASeatCapacity `json:"capacityBySeat,omitempty"`
	CheckedAt         time.Time        `json:"checkedAt"`
	DeploymentAllowed bool             `json:"deploymentAllowed"`
	Issues            []HAProblem      `json:"issues"`
	ReleaseBlockers   []HAProblem      `json:"releaseBlockers"`
	Members           []HAMemberCheck  `json:"members"`
	Recovery          *HARecoveryCheck `json:"recovery,omitempty"`
	Connections       HAConnections    `json:"connections"`
	ReconnectPlan     *HAReconnectPlan `json:"reconnectPlan,omitempty"`
	Services          []HAServiceCheck `json:"services"`
	DomainLoss        []HADomainLoss   `json:"domainLoss"`
}

type HAMemberCheck struct {
	HAInventoryNode
	AgentSHA256 string         `json:"agentSha256,omitempty"`
	Resources   *HostResources `json:"resources,omitempty"`
	FreePorts   []int          `json:"freePorts"`
	Usable      bool           `json:"usable"`
}

type HARecoveryCheck struct {
	BackupID        string    `json:"backupId"`
	CreatedAt       time.Time `json:"createdAt"`
	Revision        int64     `json:"revision"`
	PostgresVersion int       `json:"postgresVersion"`
	TemplateSHA256  string    `json:"templateSha256"`
	ImageID         string    `json:"imageId"`
}

type HAConnections struct {
	Limit        int `json:"limit"`
	Steady       int `json:"steady"`
	Overlap      int `json:"overlap"`
	Reconnect    int `json:"reconnect"`
	Operations   int `json:"operations"`
	Headroom     int `json:"headroom"`
	PoolClients  int `json:"poolClients"`
	PoolCapacity int `json:"poolCapacity"`
}

// HAReconnectPlan estimates a full writer reconnect during rollout.
// A zero batch indicates no safe concurrent reconnect budget. Older reports
// omit the entire estimate, which is distinct from a computed zero.
type HAReconnectPlan struct {
	BackendPeak  int `json:"backendPeak"`
	BackendBatch int `json:"backendBatch"`
	BackendWaves int `json:"backendWaves"`
	PoolPeak     int `json:"poolPeak"`
}

type HAServiceCheck struct {
	Name          string `json:"name"`
	Planned       int    `json:"planned"`
	Usable        int    `json:"usable"`
	MinimumReady  int    `json:"minimumReady"`
	Surge         int    `json:"surge"`
	Backend       int    `json:"backend"`
	PoolClients   int    `json:"poolClients"`
	OneLossMargin int    `json:"oneLossMargin"`
}

type HADomainLoss struct {
	Domain           string           `json:"domain"`
	SurvivingMembers int              `json:"survivingMembers"`
	HTTP             int              `json:"http"`
	SQL              int              `json:"sql"`
	Writer           int              `json:"writer"`
	PoolMargin       int              `json:"poolMargin"`
	PoolReconnect    *HAPoolReconnect `json:"poolReconnect,omitempty"`
	ServiceMargins   map[string]int   `json:"serviceMargins"`
}

// HAPoolReconnect describes how many old Supavisor client connections can
// temporarily coexist with their replacements after one domain is lost.
type HAPoolReconnect struct {
	SurvivingCapacity int `json:"survivingCapacity"`
	OverlapSlots      int `json:"overlapSlots"`
	Waves             int `json:"waves"`
}
