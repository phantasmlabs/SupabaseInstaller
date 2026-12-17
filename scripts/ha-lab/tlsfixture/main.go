// Issue isolated, short-lived lab certificates to the runner over a pipe.
// There is no disk output, API endpoint, external CA or project key input.
package main

import (
	"encoding/json"
	"os"
	"time"

	"supabase-manager/internal/hapki"
)

func issue() bool {
	info, err := os.Stdout.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return false
	}
	if len(os.Args) == 3 && os.Args[2] == "postgres" {
		pg, err := hapki.IssuePostgres(os.Args[1], time.Now().UTC())
		return err == nil && json.NewEncoder(os.Stdout).Encode(pg) == nil
	}
	if len(os.Args) != 2 {
		return false
	}
	bundle, err := hapki.Issue(os.Args[1], time.Now().UTC())
	if err != nil {
		return false
	}
	defer bundle.Clear()
	files := map[string]map[string][]byte{"probe": bundle.Probe, "rejoin-a": bundle.RejoinA}
	for i, m := range bundle.Members {
		suffix := string(rune('a' + i))
		files["dcs-"+suffix] = m.Etcd
		files["pg-"+suffix] = m.Patroni
	}
	return json.NewEncoder(os.Stdout).Encode(files) == nil
}

func main() {
	if !issue() {
		os.Exit(1)
	}
}
