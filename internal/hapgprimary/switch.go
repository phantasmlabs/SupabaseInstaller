package hapgprimary

import (
	"context"
	_ "embed"
	"strings"
)

func (m *member) runningID(ctx context.Context, run command) (string, error) {
	if !m.environment(ctx, run) {
		return "", unavailable
	}
	raw, err := run(ctx, nil, "container", "ls", "--no-trunc", "--filter", "label="+m.owner+"="+m.label, "--format", "{{.ID}}")
	id := strings.TrimSpace(string(raw))
	if err != nil || !dockerID.MatchString(id) {
		return "", unavailable
	}
	c, ok := m.inspect(ctx, run, id)
	if !ok || !c.State.Running || !m.matches(c) {
		return "", unavailable
	}

	return id, nil
}
