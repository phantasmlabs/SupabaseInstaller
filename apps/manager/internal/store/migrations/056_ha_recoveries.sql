-- Regional enrollments have a separate identity and lifecycle. No foreign keys to
-- local projects or HA servers: a restored Manager may not contain the old site.
CREATE TABLE ha_recoveries (
    project_id TEXT PRIMARY KEY,
    system_id TEXT NOT NULL,
    attempt TEXT NOT NULL UNIQUE,
    manifest_sha256 TEXT NOT NULL,
    controller TEXT NOT NULL,
    witness TEXT NOT NULL,
    public_key BLOB NOT NULL CHECK(length(public_key)=32),
    term TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK(revision>0),
    sequence INTEGER NOT NULL DEFAULT 0 CHECK(sequence>=0),
    observed_at TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','healthy','degraded','fenced','retired')),
    primary_seat TEXT NOT NULL DEFAULT '',
    standby_seats TEXT NOT NULL DEFAULT ''
);
-- Keep retired attempts even when the project is enrolled under a new identity.
CREATE TABLE ha_retired_recovery_attempts (attempt TEXT PRIMARY KEY);
