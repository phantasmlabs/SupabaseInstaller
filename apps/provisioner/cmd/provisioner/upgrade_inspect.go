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
	"supabase-manager/internal/contracts"
)

// Local Linux host only. No HTTP route, no daemon startup or enrollment.
func inspectInstaller(capture bool) error {
	var req dbbackup.InstallerRequest
	var point struct {
		Request dbbackup.InstallerRequest
		Binding dbbackup.InstallerBinding
		Storage string
		Backup  string
	}
	var input any = &req
	if capture {
		input = &point
	}
	limited := &io.LimitedReader{R: os.Stdin, N: 4097}
	d := json.NewDecoder(limited)
	d.DisallowUnknownFields()
	if d.Decode(input) != nil || d.Decode(new(any)) != io.EOF || limited.N == 0 || os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" || os.Getenv("DOCKER_CONTEXT") != "" || os.Getenv("PROVISIONER_MODE") != "" {
		return dbbackup.ErrVerification
	}
	if capture {
		req = point.Request
		if req.Status != contracts.ProjectStatusRunning || !contracts.ValidBackupID(point.Backup) {
			return dbbackup.ErrVerification
		}
	}
	fs, err := projectfs.OpenExisting(os.Getenv("PROJECT_ROOT"))
	if err != nil {
		return err
	}
	defer fs.Close()
	timeout := 5 * time.Minute
	if capture {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	result, err := dbbackup.InspectInstaller(ctx, fs, compose.NewRunner(compose.OSExecutor{}), req)
	if err != nil {
		return err
	}
	if capture {
		if result != point.Binding {
			return dbbackup.ErrVerification
		}
		repo, e := backupRepository()
		if e != nil || repo == nil {
			return dbbackup.ErrStorage
		}
		dir, e := fs.ProjectPath(req.Slug)
		if e != nil {
			return e
		}
		backup, e := repo.CaptureInstallerR2(ctx, req, result, dir, point.Backup, point.Storage)
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(backup)
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
