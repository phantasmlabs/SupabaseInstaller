package contracts

import (
	"errors"
	"strconv"
	"strings"
)

// PreservedProject is a negative capability. The named deployment is not
// authorized for inspection, migration, automatic enrollment or tenant work.
type PreservedProject struct {
	Slug     string
	ID       string
	Revision int64
}

func ParsePreservedProjects(raw string) ([]PreservedProject, error) {
	if raw == "" {
		return nil, nil
	}
	invalid := errors.New("invalid preserved project policy")
	if len(raw) > 20<<10 || strings.Count(raw, ",") >= 64 {
		return nil, invalid
	}
	seen := map[string]bool{}
	var result []PreservedProject
	var last string
	for _, entry := range strings.Split(raw, ",") {
		p := strings.Split(entry, ":")
		if len(p) != 4 || !ValidBackupSlug(p[0]) || p[0] <= last || !ValidBackupID(p[1]) || seen[p[1]] || !sha256Pattern.MatchString(p[3]) {
			return nil, invalid
		}
		rev, err := strconv.ParseInt(p[2], 10, 64)
		if err != nil || rev < 1 || strconv.FormatInt(rev, 10) != p[2] {
			return nil, invalid
		}
		result = append(result, PreservedProject{Slug: p[0], ID: p[1], Revision: rev})
		last, seen[p[1]] = p[0], true
	}
	return result, nil
}
