package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"time"

	"supabase-manager/apps/provisioner/internal/haapp"
)

// Keep one gateway alive throughout all checks. A stopped process disappears
// from Docker DNS, while a paused one retains its address but cannot serve.
func exerciseGateway(ctx context.Context, r *haapp.Runtime, project string, rest, functions int) (result error) {
	before, err := r.IDs(ctx)
	if err != nil {
		return err
	}
	gateway, err := haapp.StartGateway(ctx, project)
	if err != nil {
		return err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		result = errors.Join(result, gateway.Stop(c))
	}()
	verify := func(phase string, n, m int) error {
		if err := haapp.ProbeGateway(ctx, project, n, m); err != nil {
			return fmt.Errorf("gateway %s: %w", phase, err)
		}
		return nil
	}
	recovered := func(phase string) error {
		if err := checkReplicas(ctx, r, project, rest, functions); err != nil {
			return err
		}
		after, err := r.IDs(ctx)
		if err != nil || !slices.Equal(before["rest"], after["rest"]) || !slices.Equal(before["functions"], after["functions"]) {
			return errors.New("application replica replaced")
		}
		return verify(phase, rest, functions)
	}
	if err := verify("initial", rest, functions); err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, "docker", "container", "stop", "--time", "10", before["rest"][0]).Run(); err != nil {
		return errors.New("cannot stop lab REST replica")
	}
	if r.Check(ctx) == nil {
		return errors.New("stopped REST replica reported healthy")
	}
	if err := verify("REST withdrawal", rest-1, functions); err != nil {
		return err
	}
	if err := r.Start(ctx); err != nil {
		return err
	}
	if err := recovered("REST recovery"); err != nil {
		return err
	}
	if err := withPausedFunction(ctx, before["functions"][0], func() error {
		if r.Check(ctx) == nil {
			return errors.New("paused function reported healthy")
		}
		return verify("Functions withdrawal", rest, functions-1)
	}); err != nil {
		return err
	}
	return recovered("Functions recovery")
}

func withPausedFunction(ctx context.Context, id string, check func() error) (result error) {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Let an issued pause settle even when the caller cancels.
	pause, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := exec.CommandContext(pause, "docker", "container", "pause", id).Run(); err != nil {
		return errors.New("cannot pause lab function")
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := exec.CommandContext(c, "docker", "container", "unpause", id).Run(); err != nil {
			result = errors.Join(result, errors.New("cannot resume lab function"))
		}
	}()
	return check()
}
