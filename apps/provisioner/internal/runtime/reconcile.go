package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/proxy"
	"supabase-manager/apps/provisioner/internal/render"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/diagnostic"

	"gopkg.in/yaml.v3"
)

// Reconcile renders and atomically applies one complete project configuration.
// The request contains the complete canonical state. Legacy revision fields
// are accepted for wire compatibility but are deliberately ignored: the
// Manager serializes writes and the runtime always applies the supplied state.
func (backend *Backend) Reconcile(ctx context.Context, request contracts.ReconcileProjectRequest) (contracts.ReconcileProjectResponse, error) {
	// Gate the workflow before claiming a lock, replaying an operation, writing
	// any metadata or resolving a template. Recovery must never enter bootstrap.
	if err := request.InitializationMode.Validate(); err != nil {
		return contracts.ReconcileProjectResponse{}, err
	}
	if err := backend.projectFS.CheckReconcileProjectPath(request.Slug); err != nil {
		return contracts.ReconcileProjectResponse{}, err
	}
	release, err := backend.beginRuntimeMutation(request.Slug)
	if err != nil {
		return contracts.ReconcileProjectResponse{}, err
	}
	defer release()
	slog.Info("runtime reconciliation entered", "project_id", request.ProjectID, "slug", request.Slug, "operation_id", request.OperationID)
	var result contracts.ReconcileProjectResponse
	var runtimeRollback func() error
	var runtimeRollbackSucceeded bool
	// Keep the directory pinned through metadata publication and its rollback.
	var initialDB *projectfs.InitialDatabase
	defer func() {
		if initialDB != nil {
			initialDB.Close()
		}
	}()
	metadata, err := backend.projectFS.UpdateMetadataWithRollback(request.Slug, func(metadata *projectfs.Metadata) error {
		if request.ProjectID == "" || metadata.ProjectID != "" && metadata.ProjectID != request.ProjectID || metadata.Slug != request.Slug {
			return errors.New("database target does not match project identity")
		}
		if stored, ok := metadata.Idempotency[request.IdempotencyKey]; ok {
			if err := json.Unmarshal(stored, &result); err != nil {
				return err
			}
			if result.Error != nil {
				return &contracts.ReconcileFailure{Response: result, RollbackSucceeded: result.RolledBack, RuntimeChanged: result.RuntimeChanged}
			}
			return nil
		}
		initial := metadata.Revision == 0
		if metadata.Revision < 0 || !initial && request.InitializationMode == contracts.InitializationFresh {
			return errors.New("fresh initialization requires an unused project")
		}
		if initial {
			// A template tag alone can be pinned before the first installation.
			// A recorded applied digest, project identity or runtime cannot.
			if metadata.ProjectID != "" || metadata.TemplateSHA256 != "" || metadata.Rotation != nil || len(metadata.EnabledServices) > 0 || metadata.Configuration.Revision != 0 {
				return errors.New("fresh initialization refused for inconsistent project metadata")
			}
			if err := backend.projectFS.CheckFreshDatabase(request.Slug); err != nil {
				return err
			}
		}
		// Revisions/fences belonged to the removed desired-vs-last-good protocol.
		// Keep a monotonic diagnostic value in metadata for operators, but never
		// reject a complete canonical apply because an old client supplied a stale
		// number. This is what makes Retry deterministic after a Manager restart.
		// The wire protocol carries the canonical revision in Configuration.
		// A rolled-back admission can leave gaps in the local apply count.
		applyRevision := max(request.NextRevision, request.Configuration.Revision)
		if applyRevision <= 0 {
			applyRevision = metadata.Revision + 1
		}
		applyRevision = max(applyRevision, metadata.Revision)
		// Claim the highest fence durably before rendering or touching Docker.
		// The projectfs file lock serializes this claim across Provisioner
		// processes; every later metadata publication carries the same token.
		if request.Fence > 0 && metadata.Fence < request.Fence {
			metadata.Fence = request.Fence
			if err := backend.projectFS.WriteMetadataForPhase(request.Slug, *metadata); err != nil {
				return err
			}
		}
		published := false
		fail := func(err error) error {
			var outcome *contracts.ReconcileFailure
			if !errors.As(err, &outcome) {
				outcome = &contracts.ReconcileFailure{Cause: err}
			}
			outcome.RuntimeChanged = published
			outcome.Response = contracts.ReconcileProjectResponse{OperationID: request.OperationID, ProjectID: request.ProjectID, Revision: metadata.Revision, RolledBack: outcome.RollbackSucceeded, Error: &contracts.APIError{Code: "RECONCILE_FAILED", Message: "Server runtime reconciliation failed"}, Diagnostic: redactedReconcileDiagnostic(request, outcome.Cause), DiagnosticVersion: contracts.DiagnosticVersionCompleteRedaction}
			outcome.Response.RuntimeChanged = published
			result = outcome.Response
			encoded, _ := json.Marshal(result)
			metadata.Idempotency[request.IdempotencyKey] = encoded
			return outcome
		}
		previousConfig := metadata.Configuration
		previousProxyRoute, previousProxyManaged := routeForProxy(request.Slug, previousConfig, request.Secrets)
		previousServices := append([]string(nil), metadata.EnabledServices...)
		if len(previousServices) == 0 && metadata.Revision > 0 {
			previousServices = enabledServices(previousConfig)
		}
		previousRef, previousRefErr := backend.projectFS.CurrentRuntimeGeneration(request.Slug)
		previousProject := compose.ProjectRef{Slug: request.Slug, Dir: previousRef.ProjectDir, ComposeFile: previousRef.ComposeFile, EnvFile: previousRef.EnvFile}
		currentRef, _ := backend.projectFS.CurrentRuntimeFiles(request.Slug)
		currentProject := compose.ProjectRef{Slug: request.Slug, Dir: currentRef.ProjectDir, ComposeFile: currentRef.ComposeFile, EnvFile: currentRef.EnvFile}
		locationChangeGate := metadata.Revision > 0 && request.Configuration.Services.Storage && storageLocationChanged(previousConfig.Storage, request.Configuration.Storage)
		if locationChangeGate {
			if previousRefErr != nil {
				return fail(fmt.Errorf("resolve previous runtime generation: %w", previousRefErr))
			}
			for _, inputPath := range []string{previousProject.ComposeFile, previousProject.EnvFile} {
				if inputErr := validateRuntimeInput(inputPath); inputErr != nil {
					return fail(fmt.Errorf("resolve previous runtime generation: %w", inputErr))
				}
			}
			count, countErr := backend.runner.StorageObjectCount(ctx, previousProject)
			if countErr != nil {
				return fail(fmt.Errorf("Storage contains objects: unable to determine object count: %w", countErr))
			}
			if count != 0 {
				return fail(fmt.Errorf("Storage contains objects: count=%d", count))
			}
		}
		// A regular configuration update uses the exact snapshot that created the
		// current server. Only an explicit sync selects a reviewed upgrade.
		requestedTemplate := metadata.TemplateRef
		if request.ForceRecreate || requestedTemplate == "" {
			requestedTemplate = "self-hosted/latest"
		}
		snapshot, templateErr := backend.templates.Resolve(ctx, requestedTemplate, request.ForceRecreate)
		reviewedSource, reviewed := backend.templates.(officialtemplate.DeployedSource)
		if templateErr != nil && !reviewed && request.ForceRecreate && metadata.TemplateRef != "" {
			cached, cacheErr := backend.templates.Resolve(ctx, metadata.TemplateRef, false)
			if cacheErr == nil {
				slog.Warn("official template refresh failed; using verified current cache", "project_id", request.ProjectID, "slug", request.Slug, "operation_id", request.OperationID, "template_ref", cached.Ref, "refresh_error", templateErr)
				snapshot, templateErr = cached, nil
			}
		}
		if templateErr != nil {
			return fail(fmt.Errorf("resolve official Supabase template: %w", templateErr))
		}
		composeTemplate, templateErr := render.LoadOfficialCompose(request.Configuration, snapshot.Files)
		if templateErr != nil {
			return fail(templateErr)
		}
		if reviewed {
			if err := snapshot.PinCompose(composeTemplate); err != nil {
				return fail(err)
			}
			if initial || request.ForceRecreate {
				if err := snapshot.CheckTransition(snapshot.Ref, snapshot.SHA256); err != nil {
					return fail(err)
				}
			}
			if !initial && request.ForceRecreate {
				if previousRefErr != nil {
					return fail(previousRefErr)
				}
				diff, err := projectfs.PreviewTemplate(previousProject.Dir, projectfs.RuntimeFiles{
					TemplateFiles: snapshot.Files, PreviousTemplateSHA256: metadata.TemplateSHA256,
					PreviousFunctions: previousConfig.Functions, Functions: request.Configuration.Functions,
					VisitCached: reviewedSource.VisitCached,
				})
				if err != nil {
					return fail(err)
				}
				slog.Info("official runtime file comparison", "project_id", request.ProjectID, "verified_baseline", diff.BaselineVerified, "changes", diff.Changes)
				if !diff.BaselineVerified {
					return fail(errors.New("unknown runtime file baseline; comparison only"))
				}
				if err := snapshot.CheckTransition(metadata.TemplateRef, metadata.TemplateSHA256); err != nil {
					return fail(err)
				}
				if metadata.TemplateRef != snapshot.Ref {
					if previousConfig.Services.Database {
						if err := checkReviewedDatabaseImage(previousProject.ComposeFile, composeTemplate); err != nil {
							return fail(err)
						}
					}
					if err := projectfs.CheckEdge182(previousProject.Dir); err != nil {
						return fail(err)
					}
					if previousConfig.Services.Storage {
						runner, ok := backend.runner.(interface {
							CheckStorageRLS(context.Context, compose.ProjectRef) error
						})
						if !ok {
							return fail(errors.New("cannot verify Storage RLS"))
						}
						if err := runner.CheckStorageRLS(ctx, previousProject); err != nil {
							return fail(err)
						}
					}
				}
			}

		}
		composeBytes, templateErr := yaml.Marshal(composeTemplate)
		if templateErr != nil {
			return fail(fmt.Errorf("encode official Supabase template: %w", templateErr))
		}
		slog.Info("runtime reconciliation stage", "project_id", request.ProjectID, "slug", request.Slug, "operation_id", request.OperationID, "stage", "render", "template_ref", snapshot.Ref, "template_sha256", snapshot.SHA256)
		renderInput := render.Input{
			ProjectID: request.ProjectID, ProjectName: request.ProjectName, Slug: request.Slug, APIPort: request.APIPort,
			Configuration: request.Configuration, Secrets: request.Secrets, RuntimeSecrets: request.RuntimeSecrets,
			TemplateCompose: composeBytes, TemplateEnv: snapshot.EnvExample(), TemplateFiles: snapshot.Files,
			ProvisionerImageRef:  backend.provisionerImageRef,
			UseUpstreamResources: backend.useUpstreamResources,
		}
		prefixChanged, err := backend.prepareStoragePrefix(&renderInput)
		if err != nil {
			return fail(err)
		}
		rendered, err := render.Project(renderInput)
		if err != nil {
			return fail(reconcileFailure(err, false))
		}
		if initial {
			if err := checkInitialDatabaseMounts(rendered.Compose); err != nil {
				return fail(err)
			}
		}
		if request.ForceRecreate && metadata.Revision > 0 && previousConfig.Services.Database && request.Configuration.Services.Database {
			if previousRefErr != nil {
				return fail(fmt.Errorf("resolve current runtime for PostgreSQL upgrade check: %w", previousRefErr))
			}
			if err := rejectPostgresMajorUpgrade(previousProject.ComposeFile, rendered.Compose); err != nil {
				return fail(err)
			}
		}
		var visitCached func(func(map[string][]byte)) error
		if source, ok := backend.templates.(interface {
			VisitCached(func(map[string][]byte)) error
		}); ok && request.ForceRecreate {
			visitCached = source.VisitCached
		}
		candidateRef, restore, commit, err := backend.projectFS.StageRuntimeFilesWithRef(request.Slug, projectfs.RuntimeFiles{
			Compose: []byte(rendered.Compose), Env: []byte(rendered.Env), FunctionsEnv: []byte(rendered.FunctionsEnv), MailerTemplates: rendered.MailerTemplates,
			TemplateRef: snapshot.Ref, TemplateSHA256: snapshot.SHA256, TemplateFiles: snapshot.Files,
			PreviousFunctions: previousConfig.Functions, Functions: request.Configuration.Functions,
			OnlyWorker: !initial && !request.ForceRecreate, SyncTemplate: request.ForceRecreate,
			PreviousTemplateSHA256: metadata.TemplateSHA256, VisitCached: visitCached,
		})
		if err != nil {
			return fail(reconcileFailure(err, false))
		}
		candidateProject := compose.ProjectRef{Slug: request.Slug, Dir: candidateRef.ProjectDir, ComposeFile: candidateRef.ComposeFile, EnvFile: candidateRef.EnvFile}
		newServices := append([]string(nil), rendered.EnabledComposeServices...)
		recreated := servicesToRecreate(previousConfig, request.Configuration, newServices, request.ForceRecreate)
		if prefixChanged && contains(newServices, "storage") && !contains(recreated, "storage") {
			recreated = append(recreated, "storage")
		}
		var proxyChanged bool
		var releaseConfig func(context.Context) error
		var databaseStarted bool
		disabled := difference(previousServices, newServices)
		added := difference(newServices, previousServices)
		rollback := func(cause error) error {
			rollbackCtx, cancelRollback := context.WithTimeout(context.WithoutCancel(ctx), rollbackBudget)
			defer cancelRollback()
			action := func(fn func(context.Context) error) error {
				actionCtx, cancelAction := context.WithTimeout(rollbackCtx, rollbackActionBudget)
				defer cancelAction()
				return fn(actionCtx)
			}
			var cleanupErr error
			if initialDB != nil {
				// Only resources exclusively reserved by this invocation can be
				// removed. Keep both if shutdown or ownership checks fail.
				if databaseStarted {
					cleanupErr = action(func(actionCtx context.Context) error {
						return backend.runner.DownRuntime(actionCtx, currentProject)
					})
				}
				if cleanupErr == nil {
					cleanupErr = initialDB.Verify()
				}
				if cleanupErr == nil && releaseConfig != nil {
					cleanupErr = action(releaseConfig)
				}
				if cleanupErr == nil {
					cleanupErr = initialDB.Remove(databaseStarted)
				}
				if cleanupErr != nil {
					cleanupErr = fmt.Errorf("clean up reserved initial database during rollback: %w", cleanupErr)
				}
			} else if published && len(added) > 0 {
				// The current candidate is still selected while newly added
				// containers are removed; this leaves volumes intact before restoring
				// the previous pointer.
				cleanupErr = action(func(actionCtx context.Context) error {
					return backend.runner.RemoveStopped(actionCtx, currentProject, added...)
				})
				if cleanupErr != nil {
					cleanupErr = fmt.Errorf("remove candidate services during rollback: %w", cleanupErr)
				}
			}
			rollbackErr := restore()
			if rollbackErr != nil {
				return &contracts.ReconcileFailure{Cause: errors.Join(cause, cleanupErr, fmt.Errorf("restore previous runtime during rollback: %w", rollbackErr)), RollbackSucceeded: false, RuntimeChanged: published}
			}
			if !published {
				return &contracts.ReconcileFailure{Cause: errors.Join(cause, cleanupErr), RollbackSucceeded: cleanupErr == nil}
			}
			rollbackServices := append(affectedServices(previousConfig, request.Configuration), disabled...)
			// Secret-only replacements are invisible to affectedServices.
			if contains(recreated, "auth") {
				rollbackServices = append(rollbackServices, "auth")
			}
			if prefixChanged {
				rollbackServices = append(rollbackServices, "storage")
			}
			rollbackServices = intersect(unique(rollbackServices), previousServices)
			if previousConfig.Services.Functions && contains(previousServices, "function-log-collector") && !contains(rollbackServices, "function-log-collector") {
				rollbackServices = append(rollbackServices, "function-log-collector")
			}
			var recoveryErr error
			if request.ForceRecreate && len(previousServices) > 0 {
				rollbackServices = previousServices
				if err := action(func(actionCtx context.Context) error {
					return backend.runner.RecreateRuntime(actionCtx, previousProject)
				}); err != nil {
					recoveryErr = fmt.Errorf("recreate previous runtime during rollback: %w", err)
				}
			} else if len(previousServices) > 0 && len(rollbackServices) > 0 {
				if err := action(func(actionCtx context.Context) error {
					return backend.runner.Recreate(actionCtx, previousProject, rollbackServices...)
				}); err != nil {
					recoveryErr = fmt.Errorf("recreate previous services during rollback: %w", err)
				}
			}
			if recoveryErr == nil && (request.ForceRecreate && len(previousServices) > 0 || len(rollbackServices) > 0) {
				if err := action(func(actionCtx context.Context) error {
					return backend.waitHealthy(actionCtx, request.Slug, rollbackServices)
				}); err != nil {
					recoveryErr = fmt.Errorf("check previous runtime health during rollback: %w", err)
				}
			}
			if cleanupErr != nil || recoveryErr != nil {
				return &contracts.ReconcileFailure{Cause: errors.Join(cause, cleanupErr, recoveryErr), RollbackSucceeded: false, RuntimeChanged: published}
			}
			if proxyChanged {
				if previousProxyManaged {
					if err := action(func(actionCtx context.Context) error {
						return backend.proxy.Apply(actionCtx, previousProxyRoute)
					}); err != nil {
						recoveryErr = fmt.Errorf("restore managed nginx site during rollback: %w", err)
					}
				} else if err := action(func(actionCtx context.Context) error {
					return backend.proxy.Remove(actionCtx, request.Slug)
				}); err != nil {
					recoveryErr = fmt.Errorf("remove managed nginx site during rollback: %w", err)
				}
			}
			if recoveryErr != nil {
				return &contracts.ReconcileFailure{Cause: errors.Join(cause, recoveryErr), RollbackSucceeded: false, RuntimeChanged: published}
			}
			return &contracts.ReconcileFailure{Cause: cause, RollbackSucceeded: true, RuntimeChanged: published}
		}
		if err := pointFunctionsEnvAtCandidate(candidateRef, rendered.Compose); err != nil {
			return fail(rollback(err))
		}
		slog.Info("runtime reconciliation stage", "project_id", request.ProjectID, "slug", request.Slug, "operation_id", request.OperationID, "stage", "validate_compose")
		if err := backend.runner.Validate(ctx, candidateProject); err != nil {
			return fail(rollback(err))
		}
		if request.PullImages {
			slog.Info("runtime reconciliation stage", "project_id", request.ProjectID, "slug", request.Slug, "operation_id", request.OperationID, "stage", "pull_images")
			if err := backend.runner.Pull(ctx, candidateProject); err != nil {
				return fail(rollback(fmt.Errorf("pull official runtime images: %w", err)))
			}
		}
		if err := writeCandidateCompose(candidateRef.ComposeFile, []byte(rendered.Compose)); err != nil {
			return fail(rollback(err))
		}
		if initial {

			initialDB, err = backend.projectFS.ReserveInitialDatabase(request.Slug)
			if err != nil {
				return fail(rollback(err))
			}
			releaseConfig, err = backend.runner.ReserveDatabaseConfig(ctx, currentProject, request.ProjectID)
			if err != nil {
				return fail(rollback(err))
			}
			if releaseConfig == nil {
				return fail(rollback(errors.New("missing db-config reservation")))
			}
		}
		if prefixChanged {
			// Pulling images can take minutes. Refuse to switch roots if
			// the original directory gained content during preparation.
			if stillEmpty, checkErr := backend.prepareStoragePrefix(&renderInput); checkErr != nil || !stillEmpty {
				return fail(rollback(errStoragePrefix))
			}
		}
		if err := commit(); err != nil {
			return fail(rollback(err))
		}
		published = true
		if err := backend.runner.RemoveStopped(ctx, previousProject, disabled...); err != nil {
			return fail(rollback(err))
		}
		// A replacement secret is hidden by the redacted configuration diff.
		// Compare the running container before deciding a recreation is unnecessary.
		verifyAuth := contains(newServices, "auth") && (len(request.Configuration.Auth.OAuth) > 0 || len(previousConfig.Auth.OAuth) > 0 || request.Configuration.Auth.Captcha != nil || previousConfig.Auth.Captcha != nil)
		if verifyAuth && !initial && !contains(recreated, "auth") && !contains(added, "auth") {
			matches, checkErr := backend.runner.AuthSettingsMatch(ctx, currentProject, request.Configuration.Auth, request.RuntimeSecrets)
			if checkErr != nil {
				return fail(rollback(checkErr))
			}
			if !matches {
				recreated = append(recreated, "auth")
			}
		}
		if initial {
			slog.Info("runtime reconciliation stage", "project_id", request.ProjectID, "slug", request.Slug, "operation_id", request.OperationID, "stage", "bootstrap_database")
			if err := initialDB.VerifyEmpty(); err != nil {
				return fail(rollback(err))
			}
			databaseStarted = true
			if err := backend.runner.UpDatabase(ctx, currentProject); err != nil {
				return fail(rollback(err))
			}
			if err := backend.runner.VerifyDatabaseBootstrap(ctx, currentProject); err != nil {
				return fail(rollback(err))
			}
			if err := backend.runner.SynchronizeDatabaseRolePasswords(ctx, currentProject); err != nil {
				return fail(rollback(err))
			}
			dependent := without(newServices, "db")
			if err := backend.runner.UpSelected(ctx, currentProject, dependent...); err != nil {
				return fail(rollback(err))
			}
		} else {
			slog.Info("runtime reconciliation stage", "project_id", request.ProjectID, "slug", request.Slug, "operation_id", request.OperationID, "stage", "recreate_services", "services", recreated)
			if request.ForceRecreate {
				if err := backend.runner.RecreateRuntime(ctx, currentProject); err != nil {
					return fail(rollback(err))
				}
			} else if err := backend.runner.Recreate(ctx, currentProject, recreated...); err != nil {
				return fail(rollback(err))
			}
			if err := backend.runner.UpSelected(ctx, currentProject, added...); err != nil {
				return fail(rollback(err))
			}
		}
		// The disposable acceptance harness injects one inspector failure after
		// candidate runtime apply, before normal candidate health publication.
		// The normal rollback path then restores the previous pointer and
		// recreates its affected services.
		if backend.acceptanceInspectorFailOnce.Load() && request.Configuration.Auth.OAuth != nil && backend.consumeAcceptanceInspectorFailure() {
			_, inspectErr := backend.inspector.Project(ctx, health.ProjectRef{Slug: request.Slug, Enabled: newServices})
			cause := errors.New("acceptance inspector failure")
			if inspectErr != nil {
				cause = errors.Join(cause, inspectErr)
			}
			return fail(rollback(cause))
		}
		slog.Info("runtime reconciliation stage", "project_id", request.ProjectID, "slug", request.Slug, "operation_id", request.OperationID, "stage", "wait_healthy", "services", newServices)
		if err := backend.waitHealthy(ctx, request.Slug, newServices); err != nil {
			return fail(rollback(err))
		}
		if verifyAuth {
			matches, checkErr := backend.runner.AuthSettingsMatch(ctx, currentProject, request.Configuration.Auth, request.RuntimeSecrets)
			if checkErr != nil {
				return fail(rollback(checkErr))
			}
			if !matches {
				return fail(rollback(errors.New("running Auth settings do not match requested OAuth or CAPTCHA configuration")))
			}
		}
		if err := candidateRef.VerifyTemplate(); err != nil {
			return fail(rollback(err))
		}
		if request.Configuration.Services.Database {
			system, err := backend.runner.EnsureBackupIdentity(ctx, currentProject, request.ProjectID, request.Secrets.JWTSecret, metadata.BackupSystemID)
			if err != nil {
				return fail(rollback(err))
			}
			metadata.BackupSystemID = system
		}
		if currentProxyRoute, managed := routeForProxy(request.Slug, request.Configuration, request.Secrets); managed {
			if err := backend.proxy.Apply(ctx, currentProxyRoute); err != nil {
				return fail(rollback(fmt.Errorf("apply managed nginx site: %w", err)))
			}
			proxyChanged = true
		} else if previousProxyManaged {
			if err := backend.proxy.Remove(ctx, request.Slug); err != nil {
				return fail(rollback(fmt.Errorf("remove managed nginx site: %w", err)))
			}
			proxyChanged = true
		}
		result = contracts.ReconcileProjectResponse{OperationID: request.OperationID, ProjectID: request.ProjectID, Revision: applyRevision, EnabledServices: newServices, RecreatedServices: recreated}
		encoded, _ := json.Marshal(result)
		metadata.ProjectID, metadata.ProjectName, metadata.Revision = request.ProjectID, request.ProjectName, applyRevision
		if request.Fence > 0 {
			metadata.Fence = request.Fence
		}
		metadata.Configuration = request.Configuration
		metadata.Configuration.Revision = applyRevision
		metadata.EnabledServices = append([]string(nil), newServices...)
		metadata.TemplateRef, metadata.TemplateSHA256 = snapshot.Ref, snapshot.SHA256
		metadata.Idempotency[request.IdempotencyKey] = encoded
		runtimeRollback = func() error {
			err := rollback(fmt.Errorf("metadata publication failed"))
			var failure *contracts.ReconcileFailure
			runtimeRollbackSucceeded = errors.As(err, &failure) && failure.RollbackSucceeded
			return err
		}
		return nil
	}, func() error {
		if runtimeRollback == nil {
			return nil
		}
		return runtimeRollback()
	})
	if errors.Is(err, contracts.ErrStaleConfigRevision) {
		return contracts.ReconcileProjectResponse{}, err
	}
	if err != nil {
		if !errors.Is(err, contracts.ErrInvalidReconcileRevision) && !errors.Is(err, contracts.ErrStaleConfigRevision) && result.Error == nil {
			runtimeChanged := runtimeRollback != nil
			result = contracts.ReconcileProjectResponse{OperationID: request.OperationID, ProjectID: request.ProjectID, Revision: request.ExpectedRevision, RolledBack: runtimeRollbackSucceeded, RuntimeChanged: runtimeChanged, Error: &contracts.APIError{Code: "RECONCILE_FAILED", Message: "Server runtime reconciliation failed"}, Diagnostic: redactedReconcileDiagnostic(request, err), DiagnosticVersion: contracts.DiagnosticVersionCompleteRedaction}
			err = &contracts.ReconcileFailure{Cause: err, Response: result, RollbackSucceeded: runtimeRollbackSucceeded, RuntimeChanged: runtimeChanged}
		}
		return result, err
	}
	slog.Info("runtime reconciliation completed", "project_id", request.ProjectID, "slug", request.Slug, "operation_id", request.OperationID, "revision", metadata.Revision, "recreated_services", result.RecreatedServices)
	result.Revision = metadata.Revision
	return result, nil
}

func routeForProxy(slug string, configuration contracts.ProjectConfiguration, secrets contracts.ProjectSecrets) (proxy.Route, bool) {
	if configuration.Network.HTTPSMode != contracts.HTTPSModeExternal || configuration.General.Domain == "" || configuration.Network.APIPort == 0 {
		return proxy.Route{}, false
	}
	studioUsername := strings.TrimSpace(configuration.General.StudioUsername)
	if studioUsername == "" {
		studioUsername = "supabase"
	}
	return proxy.Route{
		Slug:               slug,
		Domain:             configuration.General.Domain,
		APIPort:            configuration.Network.APIPort,
		StudioPort:         configuration.Network.StudioPort,
		StudioEnabled:      configuration.Services.Studio,
		StudioUsername:     studioUsername,
		StudioPassword:     secrets.DashboardPassword,
		CertificateFile:    managedTLSCertificateFile(configuration.Network.ManagedTLS),
		CertificateKeyFile: managedTLSPrivateKeyFile(configuration.Network.ManagedTLS),
	}, true
}

func storageLocationChanged(before, after contracts.StorageConfig) bool {
	// R2 always signs with auto; correcting a legacy region does not move bytes.
	regionChanged := before.Region != after.Region && !(before.Backend == contracts.StorageBackendR2 && after.Backend == contracts.StorageBackendR2)
	return before.Backend != after.Backend || before.Bucket != after.Bucket || regionChanged || before.Endpoint != after.Endpoint || before.AccountID != after.AccountID || before.LocalPath != after.LocalPath
}

// rejectPostgresMajorUpgrade keeps a Compose refresh from mounting an existing
// database directory with a different PostgreSQL major. Supabase documents
// major migrations as a backup-and-migrate procedure, not a container
// recreation, so the operation must stop before it pulls or changes Docker.
func rejectPostgresMajorUpgrade(previousCompose, candidateCompose string) error {
	previous, err := os.ReadFile(previousCompose)
	if err != nil {
		return fmt.Errorf("read current runtime for PostgreSQL upgrade check: %w", err)
	}
	previousMajor, previousOK := postgresMajor(string(previous))
	candidateMajor, candidateOK := postgresMajor(candidateCompose)
	if !previousOK || !candidateOK || previousMajor == candidateMajor {
		return nil
	}
	return fmt.Errorf("manual PostgreSQL major upgrade required (%d → %d): back up this server and follow Supabase's PostgreSQL upgrade guide before syncing the official runtime", previousMajor, candidateMajor)
}

func postgresMajor(compose string) (int, bool) {
	for _, line := range strings.Split(compose, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "image:") || !strings.Contains(line, "supabase/postgres:") {
			continue
		}
		image := strings.TrimSpace(strings.TrimPrefix(line, "image:"))
		tag := strings.TrimPrefix(image, "supabase/postgres:")
		major, _, _ := strings.Cut(tag, ".")
		value, err := strconv.Atoi(major)
		return value, err == nil && value > 0
	}
	return 0, false
}

func validateRuntimeInput(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("runtime input %q is not a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return file.Close()
}

func managedTLSCertificateFile(config *contracts.ManagedTLSConfig) string {
	if config == nil {
		return ""
	}
	return config.CertificateFile
}

func managedTLSPrivateKeyFile(config *contracts.ManagedTLSConfig) string {
	if config == nil {
		return ""
	}
	return config.PrivateKeyFile
}

func pointFunctionsEnvAtCandidate(ref projectfs.RuntimeRef, original string) error {
	path := filepath.ToSlash(filepath.Join(".", ".manager-runtime", "current", ".env.functions"))
	candidate, err := filepath.Rel(ref.ProjectDir, ref.FunctionsFile)
	if err != nil {
		return err
	}
	candidate = filepath.ToSlash(filepath.Join(".", candidate))
	patched := bytes.Replace([]byte(original), []byte(path), []byte(candidate), 1)
	if bytes.Equal(patched, []byte(original)) {
		return nil
	}
	return writeCandidateCompose(ref.ComposeFile, patched)
}

func writeCandidateCompose(path string, contents []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// Compose service replacement can legitimately take several minutes while
// dependent databases and migrations settle. This deadline is independent of
// the HTTP request lifecycle; the Manager runs reconciliation in a durable
// background operation.
const reconcileHealthTimeout = 5 * time.Minute

var reconcileHealthInitialPoll = time.Second
var reconcileHealthMaxPoll = 5 * time.Second

func (backend *Backend) waitHealthy(ctx context.Context, slug string, enabled []string) error {
	if len(enabled) == 0 {
		return nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, reconcileHealthTimeout)
	defer cancel()
	var lastReport health.Report
	var lastProbeErr error
	pollDelay := reconcileHealthInitialPoll
	for {
		report, err := backend.inspector.Project(checkCtx, health.ProjectRef{Slug: slug, Enabled: enabled})
		if err != nil {
			if !retryableHealthProbeError(err) {
				return err
			}
			lastProbeErr = err
		} else {
			lastReport = report
			lastProbeErr = nil
			if report.Health == contracts.HealthHealthy {
				return nil
			}
			if !reportHasTransientService(report) {
				return healthFailureError(report)
			}
		}
		if err := waitForHealthPoll(checkCtx, pollDelay); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return healthTimeoutError(lastReport, lastProbeErr)
			}
			return err
		}
		pollDelay = nextHealthPollDelay(pollDelay)
	}
}

func retryableHealthProbeError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}

// dockerControlPlaneUnavailableError means the runtime could not be observed
// during its verification window. It is deliberately distinct from an
// unhealthy service: callers must not turn an observation outage into another
// Docker/Compose mutation by attempting compensation immediately.
type dockerControlPlaneUnavailableError struct {
	cause error
}

func (e *dockerControlPlaneUnavailableError) Error() string {
	return fmt.Sprintf("Docker control plane unavailable while verifying runtime: %v", e.cause)
}

func (e *dockerControlPlaneUnavailableError) Unwrap() error { return e.cause }

func waitForHealthPoll(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func nextHealthPollDelay(current time.Duration) time.Duration {
	if current >= reconcileHealthMaxPoll {
		return reconcileHealthMaxPoll
	}
	next := current * 2
	if next > reconcileHealthMaxPoll {
		return reconcileHealthMaxPoll
	}
	return next
}

// healthFailureError preserves the per-service Docker state that caused a
// reconcile to fail. The candidate is intentionally removed during rollback,
// so this error is the only durable, secret-free diagnostic available to the
// Manager operation and Provisioner log.
func healthFailureError(report health.Report) error {
	failed := make([]string, 0)
	for _, service := range report.Services {
		if service.Health == contracts.HealthHealthy {
			continue
		}
		label := service.Name
		if service.Status != "" || service.Health != "" {
			label += fmt.Sprintf(" (%s, %s)", service.Status, service.Health)
		}
		failed = append(failed, label)
	}
	if len(failed) == 0 {
		return fmt.Errorf("runtime health is %s", report.Health)
	}
	return fmt.Errorf("runtime health is %s; services: %s", report.Health, strings.Join(failed, ", "))
}

func healthTimeoutError(report health.Report, probeErr ...error) error {
	if len(probeErr) > 0 && probeErr[0] != nil {
		return &dockerControlPlaneUnavailableError{cause: probeErr[0]}
	}
	starting := make([]string, 0)
	for _, service := range report.Services {
		if service.Health != contracts.HealthStarting {
			continue
		}
		label := service.Name
		if service.Status != "" {
			label += " (" + service.Status + ")"
		}
		starting = append(starting, label)
	}
	if len(starting) == 0 {
		return fmt.Errorf("runtime health did not become healthy before deadline")
	}
	return fmt.Errorf("runtime health did not become healthy before deadline; still starting: %s", strings.Join(starting, ", "))
}

func reportHasTransientService(report health.Report) bool {
	for _, service := range report.Services {
		if service.Health == contracts.HealthUnhealthy {
			return false
		}
		if service.Health == contracts.HealthStarting {
			return true
		}
	}
	return report.Health == contracts.HealthStarting
}

func reconcileFailure(cause error, rolledBack bool) error {
	return &contracts.ReconcileFailure{Cause: cause, RollbackSucceeded: rolledBack}
}

func redactedReconcileDiagnostic(request contracts.ReconcileProjectRequest, cause error) string {
	if cause == nil {
		return "Server runtime reconciliation failed"
	}
	var failure *contracts.ReconcileFailure
	if errors.As(cause, &failure) && failure.Cause != nil {
		cause = failure.Cause
	}
	var limited *officialtemplate.RateLimitError
	if errors.As(cause, &limited) {
		message := "GitHub API rate limit exceeded while retrieving the official Supabase runtime template."
		if !limited.Reset.IsZero() {
			message += " Retry after " + limited.Reset.UTC().Format(time.RFC3339) + "."
		}
		return message
	}
	if strings.Contains(cause.Error(), "official Supabase template") {
		return "Unable to retrieve the official Supabase runtime template. Check the server network connection and retry."
	}
	secrets := request.Secrets
	values := []string{
		secrets.DatabasePassword, secrets.JWTSecret, secrets.AnonKey, secrets.ServiceRoleKey,
		secrets.DashboardPassword, secrets.SecretKeyBase, secrets.VaultEncryptionKey,
		secrets.RealtimeDBEncryptionKey, secrets.LogflarePublicAccessToken,
		secrets.LogflarePrivateAccessToken, secrets.S3ProtocolAccessKeyID,
		secrets.S3ProtocolAccessKeySecret, secrets.PoolerTenantID,
		secrets.SupabasePublishableKey, secrets.SupabaseSecretKey, secrets.AnonKeyAsymmetric,
		secrets.ServiceRoleKeyAsymmetric, secrets.JWTKeys, secrets.JWTJWKS,
	}
	for _, value := range request.RuntimeSecrets {
		values = append(values, value)
	}
	values = append(values, diagnostic.ConfigurationSecretValues(request.Configuration)...)
	return diagnostic.Sanitize(cause.Error(), values)
}

func affectedServices(before, after contracts.ProjectConfiguration) []string {
	set := map[string]bool{}
	if before.General.SiteURL != after.General.SiteURL || before.General.Domain != after.General.Domain {
		set["auth"], set["studio"], set["api-gw"] = true, true, true
	}
	if before.General.AuthSiteURL != after.General.AuthSiteURL {
		set["auth"] = true
	}
	if before.Auth.SMTP != after.Auth.SMTP || !reflect.DeepEqual(before.Auth, after.Auth) {
		set["auth"] = true
		set["auth-templates"] = true
	}
	if !reflect.DeepEqual(before.Functions, after.Functions) {
		set["functions"] = true
	}
	if !reflect.DeepEqual(before.Realtime, after.Realtime) || before.Services.Realtime != after.Services.Realtime {
		set["realtime"] = true
	}
	if !reflect.DeepEqual(before.Storage, after.Storage) {
		set["storage"] = true
	}
	if before.Services.Imgproxy != after.Services.Imgproxy && before.Services.Storage && after.Services.Storage {
		set["storage"] = true
	}
	// Capacity belongs to the database settings in the API but does not
	// change PostgreSQL itself. Recreate only containers with new limits.
	oldCapacity, newCapacity := before.Database.Capacity, after.Database.Capacity
	before.Database.Capacity, after.Database.Capacity = nil, nil
	if !reflect.DeepEqual(before.Database, after.Database) {
		set["db"] = true
	}
	if !reflect.DeepEqual(before.Pooler, after.Pooler) {
		set["supavisor"] = true
	}
	if before.Network.Gateway != after.Network.Gateway || before.Network.HTTPSMode != after.Network.HTTPSMode || before.Network.InternalGatewayPort != after.Network.InternalGatewayPort || before.Network.APIPort != after.Network.APIPort {
		set["api-gw"] = true
	}
	if before.Network.DirectDatabasePort != after.Network.DirectDatabasePort {
		set["db"] = true
	}
	if before.Services.DirectDB != after.Services.DirectDB {
		set["db"] = true
	}
	if before.Network.PoolerPort != after.Network.PoolerPort {
		set["supavisor"] = true
	}
	if before.Network.StudioPort != after.Network.StudioPort {
		set["studio"] = true
	}
	if before.Services.Gateway != after.Services.Gateway {
		set["api-gw"] = true
	}
	if before.Services.Database != after.Services.Database {
		set["db"] = true
	}
	if before.Services.Auth != after.Services.Auth {
		set["auth"] = true
	}
	if before.Services.REST != after.Services.REST {
		set["rest"] = true
	}
	if before.Services.PostgresMeta != after.Services.PostgresMeta {
		set["meta"] = true
	}
	if before.Services.Storage != after.Services.Storage {
		set["storage"] = true
	}
	if before.Services.Functions != after.Services.Functions {
		set["functions"] = true
	}
	if before.Services.Supavisor != after.Services.Supavisor {
		set["supavisor"] = true
	}
	if before.Services.Logs != after.Services.Logs {
		set["analytics"], set["logflare"] = true, true
		set["vector"] = true
	}
	if before.Services.Vector != after.Services.Vector {
		set["vector"] = true
	}
	if before.Services.Studio != after.Services.Studio {
		set["studio"] = true
	}
	if before.Services.Logs != after.Services.Logs && before.Services.Vector && after.Services.Vector {
		set["vector"] = true
	}
	order := []string{"db", "auth", "rest", "meta", "studio", "api-gw", "envoy", "kong", "realtime", "storage", "imgproxy", "functions", "supavisor", "analytics", "logflare", "vector"}
	result := make([]string, 0, len(set))
	for _, name := range order {
		if set[name] || render.CapacityChanged(name, oldCapacity, newCapacity) {
			result = append(result, name)
		}
	}
	return result
}

func servicesToRecreate(before, after contracts.ProjectConfiguration, enabled []string, force bool) []string {
	if force {
		return append([]string(nil), enabled...)
	}
	result := intersect(affectedServices(before, after), enabled)
	if after.Services.Functions && contains(enabled, "function-log-collector") && !contains(result, "function-log-collector") {
		result = append(result, "function-log-collector")
	}
	return result
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func enabledServices(config contracts.ProjectConfiguration) []string {
	result := []string{}
	add := func(name string, enabled bool) {
		if enabled {
			result = append(result, name)
		}
	}
	add("db", config.Services.Database)
	add("api-gw", config.Services.Gateway)
	add("auth", config.Services.Auth)
	add("auth-templates", config.Services.Auth)
	add("rest", config.Services.REST)
	add("meta", config.Services.PostgresMeta)
	add("studio", config.Services.Studio)
	add("realtime", config.Services.Realtime)
	add("storage", config.Services.Storage)
	add("imgproxy", config.Services.Imgproxy)
	add("functions", config.Services.Functions)
	add("supavisor", config.Services.Supavisor)
	add("analytics", config.Services.Logs)
	add("vector", config.Services.Vector)
	return result
}

func difference(a, b []string) []string {
	set := map[string]bool{}
	for _, x := range b {
		set[x] = true
	}
	out := []string{}
	for _, x := range a {
		if !set[x] {
			out = append(out, x)
		}
	}
	return out
}
func intersect(a, b []string) []string {
	set := map[string]bool{}
	for _, x := range b {
		set[x] = true
	}
	out := []string{}
	for _, x := range a {
		if set[x] {
			out = append(out, x)
		}
	}
	return out
}
func without(a []string, name string) []string {
	out := []string{}
	for _, x := range a {
		if x != name {
			out = append(out, x)
		}
	}
	return out
}

func unique(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

func checkReviewedDatabaseImage(path string, candidate map[string]any) error {
	if err := validateRuntimeInput(path); err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var current struct {
		Services map[string]struct{ Image string }
	}
	if err := yaml.Unmarshal(raw, &current); err != nil {
		return err
	}
	services, _ := candidate["services"].(map[string]any)
	db, _ := services["db"].(map[string]any)
	expected, _ := db["image"].(string)
	live := current.Services["db"].Image
	tag, _, pinned := strings.Cut(expected, "@sha256:")
	if !pinned || tag != "supabase/postgres:17.6.1.136" || live != tag && live != expected {
		return errors.New("PostgreSQL build changed; separate migration required")
	}
	return nil
}
