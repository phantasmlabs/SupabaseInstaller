package contracts

import "errors"

var ErrWorkspaceBusy = errors.New("another operation is modifying the project workspace")

var ErrWorkspaceRotation = errors.New("database password rotation requires verification")

type WorkspaceCleanupOptions struct {
	ClearDenoCache     bool `json:"clearDenoCache"`
	ClearContainerLogs bool `json:"clearContainerLogs"`
}

type WorkspaceCleanupResult struct {
	FunctionLogs         int64    `json:"functionLogs"`
	FunctionLogFiles     int      `json:"functionLogFiles"`
	TemporaryDirectories int      `json:"temporaryDirectories"`
	DenoCacheCleared     bool     `json:"denoCacheCleared"`
	ContainerLogsCleared int      `json:"containerLogsCleared"`
	Warnings             []string `json:"warnings"`
}
