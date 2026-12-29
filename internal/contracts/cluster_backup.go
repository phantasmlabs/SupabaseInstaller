package contracts

import (
	"encoding/json"
	"errors"
	"regexp"
)

// ClusterBackupRequest deliberately excludes paths, credentials and destination
// selectors. An empty object preserves the database-only operation.
type ClusterBackupRequest struct {
	Scope string
	Point string
}

var jointPointID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (req *ClusterBackupRequest) UnmarshalJSON(data []byte) error {
	var fields map[string]string
	invalid := errors.New("invalid cluster backup request")
	if rejectDuplicateJSONKeys(data) != nil || json.Unmarshal(data, &fields) != nil || fields == nil {
		return invalid
	}
	scope, point := fields["scope"], fields["point"]
	switch {
	case len(fields) == 0:
	case len(fields) == 1 && scope == "joint":
	case len(fields) == 2 && scope == "jointRestore" && jointPointID.MatchString(point):
	default:
		return invalid
	}
	*req = ClusterBackupRequest{Scope: scope, Point: point}
	return nil
}
