// Render only synthetic HA lab resources. Credentials never pass through this command.
package main

import (
	"encoding/json"
	"os"

	"supabase-manager/internal/haconfig"
)

func main() {
	secure := len(os.Args) == 4 && os.Args[3] == "--dcs-tls"
	workspace := len(os.Args) == 4 && os.Args[3] == "--workspace"
	if len(os.Args) != 3 && !secure && !workspace {
		os.Exit(2)
	}
	p, err := haconfig.Render(os.Args[1], os.Args[2], 64, false, [3]haconfig.Placement{{NodeID: "a", WriterPort: 5432}, {NodeID: "b", WriterPort: 5432}, {NodeID: "c"}})
	if err == nil && secure {
		p, err = haconfig.WithDCSTLS(p)
	}
	if err == nil && workspace {
		p, err = haconfig.WorkspaceTLS(p)
	}
	if err != nil || json.NewEncoder(os.Stdout).Encode(p) != nil {
		os.Exit(1)
	}
}
