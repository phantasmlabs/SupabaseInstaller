package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/apps/provisioner/internal/projectfs"
)

// Local Linux host only. No HTTP route, no daemon startup or enrollment.
func inspectInstaller() error {
	var req dbbackup.InstallerRequest
	d := json.NewDecoder(io.LimitReader(os.Stdin, 4096))
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" || os.Getenv("DOCKER_CONTEXT") != "" || os.Getenv("PROVISIONER_MODE") != "" {
		return dbbackup.ErrVerification
	}
	fs, err := projectfs.OpenExisting(os.Getenv("PROJECT_ROOT"))
	if err != nil {
		return err
	}
	defer fs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	result, err := dbbackup.InspectInstaller(ctx, fs, compose.NewRunner(compose.OSExecutor{}), req)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
