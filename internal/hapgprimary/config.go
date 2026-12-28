package hapgprimary

import (
	_ "embed"
)

//go:embed start.sh
var startScript string

//go:embed rest.py
var restScript string

const runtimeDir = "/run/supabase-ha"
