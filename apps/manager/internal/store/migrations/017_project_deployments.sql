CREATE TABLE project_deployments (
  project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
  mode TEXT NOT NULL CHECK (mode IN ('standalone', 'ha')),
  node_id TEXT NOT NULL CHECK (length(node_id) > 0),
  generation INTEGER NOT NULL CHECK (generation > 0)
);

INSERT INTO project_deployments(project_id, mode, node_id, generation)
SELECT id, 'standalone', 'local', 1 FROM projects;
