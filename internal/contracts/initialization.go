package contracts

import (
	"encoding/json"
	"errors"
)

// InitializationMode identifies the intended database initialization workflow.
type InitializationMode string

const (
	InitializationFresh        InitializationMode = "fresh"
	InitializationRestore      InitializationMode = "restore"
	InitializationStandbyClone InitializationMode = "standby_clone"
	InitializationRejoin       InitializationMode = "rejoin"
)

// Validate gates the currently implemented reconcile workflows. An omitted
// mode supports both first install and updates from existing Managers.
func (m InitializationMode) Validate() error {
	switch m {
	case "", InitializationFresh:
		return nil
	case InitializationRestore, InitializationStandbyClone, InitializationRejoin:
		return errors.New("database initialization mode " + string(m) + " is not supported by reconcile")
	default:
		return errors.New("unknown database initialization mode")
	}
}

func (m *InitializationMode) UnmarshalJSON(data []byte) error {
	if *m != "" {
		return errors.New("duplicate database initialization mode")
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil || value == "" {
		return errors.New("database initialization mode must be a nonempty string")
	}
	*m = InitializationMode(value)
	return nil
}
