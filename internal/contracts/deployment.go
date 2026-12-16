package contracts

import (
	"bytes"
	"encoding/json"
	"errors"
)

type DeploymentMode string

const (
	DeploymentModeStandalone DeploymentMode = "standalone"
	DeploymentModeHA         DeploymentMode = "ha"
	LocalNodeID                             = "local"
)

var (
	ErrDeploymentUnavailable = errors.New("server deployment is unavailable")
	ErrInvalidDeploymentMode = errors.New("invalid deployment mode")
)

// DeploymentDraft is the caller-owned part of a new deployment. A legacy
// request can omit the whole object. An explicit object must specify a mode.
type DeploymentDraft struct {
	Mode DeploymentMode `json:"mode"`
}

func (d *DeploymentDraft) UnmarshalJSON(data []byte) error {
	// Read exactly one mode. In particular, a duplicate key must not turn
	// an unsupported target into a standalone install via last-value-wins.
	dec := json.NewDecoder(bytes.NewReader(data))
	open, err := dec.Token()
	if err != nil || open != json.Delim('{') || d.Mode != "" {
		return errors.New("expected a single deployment object")
	}
	key, err := dec.Token()
	var mode DeploymentMode
	if err != nil || key != "mode" || dec.Decode(&mode) != nil || mode == "" || dec.More() {
		return errors.New("deployment requires exactly one non-empty mode")
	}
	d.Mode = mode
	return nil
}

func (d DeploymentDraft) ValidateCreate() error {
	switch d.Mode {
	case "", DeploymentModeStandalone:
		return nil
	case DeploymentModeHA:
		return ErrDeploymentUnavailable
	default:
		return ErrInvalidDeploymentMode
	}
}

// ProjectDeployment is stored separately from editable service settings.
// Physical routing information stays inside Manager.
type ProjectDeployment struct {
	Mode       DeploymentMode `json:"mode"`
	NodeID     string         `json:"-"`
	Generation int64          `json:"-"`
}

func LocalDeployment() ProjectDeployment {
	return ProjectDeployment{Mode: DeploymentModeStandalone, NodeID: LocalNodeID, Generation: 1}
}

// P0 has exactly one supported topology. Missing records, other nodes and
// newer generations must never fall through to this machine's Docker daemon.
func (d ProjectDeployment) ValidateLocal() error {
	if d != LocalDeployment() {
		return ErrDeploymentUnavailable
	}
	return nil
}
