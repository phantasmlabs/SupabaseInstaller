import { sessionQueryOptions } from '@/api/session'
import { applyRuntimeBatch, readConfiguration } from '../../ha/runtimeConfiguration'
import { ProjectWorkerAccess } from '../WorkerAccess'
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { RotateCw } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import {
  Link,
  Navigate,
  useNavigate,
  useParams,
  useSearchParams,
} from "react-router-dom";
import { toast } from "sonner";
import { Alert } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { APIError, apiFetch } from "../../../api/client";
import type {
  DatabaseConfig,
  FunctionsConfig,
  GeneralConfig,
  NetworkConfig,
  PoolerConfig,
  RedactedProjectConfiguration,
  Services,
  StorageConfig,
} from "../../../api/types";
import { OperationPanel } from "../../operations/OperationPanel";
import { DatabaseSection } from "./DatabaseSection";
import { FunctionsSection } from "./FunctionsSection";
import { GeneralSection } from "./GeneralSection";
import { NetworkSection, type TLSUpload } from "./NetworkSection";
import { PoolerSection } from "./PoolerSection";
import { RealtimeSection } from "./RealtimeSection";
import { SecretsSection } from "./SecretsSection";
import { ServicesSection } from "./ServicesSection";
import { StorageSection } from "./StorageSection";
import {
  affectedServices,
  CONFIGURATION_SECTIONS,
  dirtyLabels,
  normalizeRedactedConfiguration,
  sectionImpact,
  sectionLabel,
  SECTION_LABELS,
  type ConfigurationSection,
  type PendingConfigurationSave,
} from "./types";
import { useConfigurationMutation } from "./useConfigurationMutation";

type Snapshot = {
  readOnlyValues?: Record<string, string>;
  workerLimitsEnabled?: boolean;
  projectId: string;
  revision: number;
  lastGoodRevision: number;
  configuration: RedactedProjectConfiguration;
  connectionBudget?: {
    limit: number; steady: number; overlap: number; operations: number; reconnect: number;
    headroom: number; poolClients: number; poolCapacity: number;
  };
  projectUrl?: string;
  anonKey?: string;
};
type SaveInput = {
  value: unknown;
  dirty: unknown;
  setError: (name: string, message: string) => void;
};
const projectSettingsGroups: ReadonlyArray<{
  label: string;
  items: readonly ConfigurationSection[];
}> = [
  { label: "Project", items: ["general", "secrets"] },
  {
    label: "Infrastructure",
    items: [
      "services",
      "database",
      "storage",
      "realtime",
      "functions",
      "pooler",
      "network",
    ],
  },
];

function ProjectSettingsNavigation({
  projectId,
  section,
}: {
  projectId: string;
  section: ConfigurationSection;
}) {
  return (
    <nav
      aria-label="Project settings navigation"
      className="project-settings-navigation"
    >
      <header className="project-settings-navigation-title">
        <h1>Project Settings</h1>
      </header>
      {projectSettingsGroups.map((group) => (
        <section
          className="project-settings-navigation-group"
          key={group.label}
          aria-labelledby={`project-settings-${group.label.toLowerCase()}`}
        >
          <h2
            id={`project-settings-${group.label.toLowerCase()}`}
            className="project-settings-navigation-label"
          >
            {group.label.toUpperCase()}
          </h2>
          {group.items.length > 0 && (
            <ul className="project-settings-navigation-list">
              {group.items.map((item) => (
                <li key={item}>
                  <Link
                    to={`/projects/${projectId}/configuration${item === "general" ? "" : `?section=${item}`}`}
                    className="project-settings-navigation-link"
                    aria-current={section === item ? "page" : undefined}
                  >
                    {SECTION_LABELS[item]}
                  </Link>
                </li>
              ))}
            </ul>
          )}
        </section>
      ))}
    </nav>
  );
}

function maintenance(error: unknown) {
  return error instanceof APIError && error.status === 409 && error.code === 'INSTALLER_MAINTENANCE'
}

export function ConfigurationPage() {
  const { projectId = "" } = useParams();
  const [params] = useSearchParams();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const cluster = projectId.startsWith("ha.k3s-");
  const binding = useQuery({ ...sessionQueryOptions(), enabled: false }).data?.k3sSocial
  const studioPort = binding?.id === projectId ? Number(binding.studioPort || 0) : 0
  const requested = params.get("section") ?? "general";
  const authenticationRedirect =
    requested === "smtp"
      ? "emails"
      : requested === "auth" || requested === "oauth"
        ? "sign-in-providers"
        : undefined;
  const section: ConfigurationSection = CONFIGURATION_SECTIONS.includes(
    requested as ConfigurationSection,
  )
    ? (requested as ConfigurationSection)
    : "general";
  const configuration = useQuery({
    queryKey: ["project-configuration", projectId],
    queryFn: () =>
      readConfiguration(projectId) as Promise<Snapshot>,
    enabled: Boolean(projectId) && !authenticationRedirect,
    refetchInterval: query => maintenance(query.state.error) ? 5000 : false,
  });
  const [pending, setPending] = useState<PendingConfigurationSave>();
  const [operation, setOperation] = useState<{
    projectId: string;
    operationId: string;
  }>();
  const [conflict, setConflict] = useState(false);
  const [rotateOpen, setRotateOpen] = useState(false);
  const [rotatePassword, setRotatePassword] = useState("");
  const [reloadNonce, setReloadNonce] = useState(0);
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const config = useMemo(
    () =>
      configuration.data
        ? normalizeRedactedConfiguration(configuration.data.configuration)
        : undefined,
    [configuration.data?.configuration, configuration.data?.revision],
  );
  const handleConfigurationQueued = (result: {
    projectId: string;
    operationId: string;
  }) => {
    setPending(undefined);
    if (cluster && !result.operationId) setReloadNonce(value => value + 1);
    if (result.operationId) setOperation({
      projectId: result.projectId,
      operationId: result.operationId,
    });
    setConflict(false);
    setFieldErrors({});
  };
  const handleConfigurationError = (error: Error) => {
    if (error instanceof APIError && error.status === 409) {
      setConflict(true);
      setPending(undefined);
    }
    if (error instanceof APIError && error.fields) setFieldErrors(error.fields);
    toast.error(error.message);
  };
  const update = useConfigurationMutation(
    projectId,
    configuration.data?.revision ?? 0,
    (result) => {
      handleConfigurationQueued(result);
      toast.success(result.operationId ? "Configuration update queued" : "Configuration applied");
    },
    handleConfigurationError,
  );
  const uploadTLS = useMutation({
    mutationFn: async (input: TLSUpload) => {
      if (cluster) {
        if (!input.certificate || !input.privateKey || !configuration.data) throw new Error("Choose a certificate and matching private key.")
        const pair = { certificateName: input.certificateName.trim(), certificate: await input.certificate.text(), privateKey: await input.privateKey.text() }
        return applyRuntimeBatch(projectId, configuration.data.revision, new Map([["networkTLS", JSON.stringify(pair)]]))
      }
      const body = new FormData();
      body.set("certificateName", input.certificateName);
      if (input.certificate) body.set("certificate", input.certificate);
      if (input.privateKey) body.set("privateKey", input.privateKey);
      return apiFetch<{ projectId: string; operationId: string }>(
        `/api/projects/${projectId}/configuration/network/tls`,
        { method: "PATCH", body },
      );
    },
    onSuccess: (result) => {
      handleConfigurationQueued(result);
      if (cluster) void queryClient.invalidateQueries({ queryKey: ["project-configuration", projectId] })
      toast.success(cluster ? "TLS certificate applied" : "TLS certificate update queued");
    },
    onError: (error) =>
      handleConfigurationError(
        error instanceof Error ? error : new Error("TLS certificate upload failed"),
      ),
  });
  const rotate = useMutation({
    mutationFn: () =>
      apiFetch<{ projectId: string; operationId: string }>(
        `/api/projects/${projectId}/secrets/databasePassword/rotate`,
        { method: "POST", body: JSON.stringify({ password: rotatePassword }) },
      ),
    onSuccess: (result) => {
      setRotateOpen(false);
      setRotatePassword("");
      if (!cluster) setOperation(result)
      else void queryClient.invalidateQueries({ queryKey: ["project-configuration",projectId] })
      toast.success("Database password rotation queued");
    },
    onError: (error: Error) => toast.error(error.message),
  });
  useEffect(() => {
    if (!authenticationRedirect && requested !== section)
      navigate(`/projects/${projectId}/configuration?section=${section}`, {
        replace: true,
      });
  }, [authenticationRedirect, navigate, projectId, requested, section]);
  const submit = ({ value, dirty, setError }: SaveInput) => {
    const labels = [...new Set(dirtyLabels(dirty).map((name) =>
      section === "database" && name.startsWith("capacity.")
        ? "Project capacity → " + name.split(".")[1]
        : name.replaceAll(".", " → "),
    ))];
    if (!labels.length || !config) return;
    const services = affectedServices(section, dirty, value, config.services, config.database as DatabaseConfig);
    const impact =
      section === "database" && !services.length ? "none" :
      section === "services" && value && typeof value === "object"
        ? serviceImpact(dirty, value, config.services)
        : sectionImpact(section, value, config.services);
    setPending({ section, value, labels, services, impact, setError });
  };
  const save = (input: SaveInput) => submit(input);
  const reload = async () => {
    setConflict(false);
    setFieldErrors({});
    setPending(undefined);
    await configuration.refetch();
    setReloadNonce((value) => value + 1);
  };
  const completed = async () => {
    await Promise.all([
      queryClient.invalidateQueries({
        queryKey: ["project-configuration", projectId],
      }),
      queryClient.invalidateQueries({ queryKey: ["project", projectId] }),
    ]);
    setOperation(undefined);
  };
  if (authenticationRedirect)
    return (
      <Navigate
        to={`/projects/${projectId}/authentication/${authenticationRedirect}`}
        replace
      />
    );
  if (configuration.isLoading)
    return (
      <main className="page">
        <div className="empty-state">Loading configuration…</div>
      </main>
    );
  const paused = maintenance(configuration.error)
  if ((configuration.error && !paused) || !configuration.data || !config)
    return (
      <main className="page">
        <Alert variant={paused ? "default" : "destructive"}>
          {paused ? "Maintenance in progress. Settings will refresh automatically." : "Unable to load project configuration."}
        </Alert>
      </main>
    );
  if (operation)
    return (
      <main className="page configuration-page">
        <div className="page-heading">
          <div>
            <p className="eyebrow">Configuration operation</p>
            <h1>Applying project configuration</h1>
            <p className="muted">
              The runtime is reconciled in the background. This panel remains
              available until completion.
            </p>
          </div>
        </div>
        <OperationPanel
          operationId={operation.operationId}
          projectId={projectId}
          projectName={projectId}
          onSucceeded={completed}
        />
      </main>
    );
  return (
    <section className="project-settings-workspace" data-density="dashboard">
      <ProjectSettingsNavigation projectId={projectId} section={section} />
      <div className="project-settings-content">
        <main className="page configuration-page">
          <div className="page-heading">
            <div>
              <p className="eyebrow">Installed project</p>
              <h1>{SECTION_LABELS[section]}</h1>
              <p className="muted">
                {configuration.data.readOnlyValues ? cluster && ["general","functions","storage","realtime"].includes(section)
                    ? "Cluster settings · Project Worker permissions are shown below." : "Read-only · These settings cannot be changed here." :
                  cluster ? "Cluster settings · Changes apply to all workers." : "Typed settings for this Supabase host. Secrets remain encrypted and redacted."}
              </p>
            </div>
            <Badge variant="outline">
              Revision {configuration.data.revision}
            </Badge>
          </div>
          {paused && <Alert>Maintenance in progress. Showing the last verified settings. Updates are paused.</Alert>}
          {conflict && (
            <Alert variant="destructive" className="mb-4">
              <div className="flex items-center justify-between gap-3">
                <span>
                  This configuration is stale. Your dirty fields are preserved.
                </span>
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => void reload()}
                >
                  Reload
                </Button>
              </div>
            </Alert>
          )}
          {Object.keys(fieldErrors).length > 0 && (
            <Alert variant="destructive" className="mb-4">
              <strong>Some fields need attention</strong>
              <ul className="mt-1 list-disc pl-5">
                {Object.entries(fieldErrors).map(([field, message]) => (
                  <li key={field}>
                    {field.replace(/^(auth\.|storage\.|functions\.)/, "")}:{" "}
                    {message}
                  </li>
                ))}
              </ul>
            </Alert>
          )}
          {configuration.data.readOnlyValues ? (
            <>
              {cluster && ["general","functions","storage","realtime"].includes(section) && <ProjectWorkerAccess projectId={projectId}
                revision={configuration.data.revision} section={section} refreshing={paused || configuration.fetchStatus !== "idle"} />}
              <ClusterSettingsView section={section} values={configuration.data.readOnlyValues} />
            </>
          ) : <div key={`${section}-${reloadNonce}`}>
            {section === "general" && (
              <GeneralSection cluster={cluster}
                revision={configuration.data.revision}
                initial={config.general}
                onSave={save}
                serverErrors={fieldErrors}
              />
            )}
            {section === "services" && (
              <ServicesSection cluster={cluster}
                revision={configuration.data.revision}
                initial={config.services}
                onSave={save}
              />
            )}
            {section === "storage" && (
              <StorageSection
                revision={configuration.data.revision}
                initial={config.storage as StorageConfig}
                storageEnabled={config.services.storage}
                onSave={save}
              />
            )}
            {section === "realtime" && (
              <RealtimeSection
                revision={configuration.data.revision}
                initial={config.realtime}
                enabled={config.services.realtime}
                onSave={save}
              />
            )}
            {section === "functions" && (
              <FunctionsSection
                workerLimitsEnabled={configuration.data.workerLimitsEnabled}
                cluster={cluster}
                revision={configuration.data.revision}
                initial={config.functions as FunctionsConfig}
                enabled={config.services.functions}
                onSave={save}
              />
            )}
            {section === "database" && (
              <DatabaseSection
                revision={configuration.data.revision}
                initial={config.database as DatabaseConfig}
                savedHeadroom={configuration.data.connectionBudget?.headroom}
                services={config.services}
                pooler={config.pooler}
                realtime={config.realtime}
                onSave={save}
                onRotate={() => setRotateOpen(true)}
              />
            )}
            {section === "pooler" && (
              <PoolerSection
                revision={configuration.data.revision}
                initial={config.pooler as PoolerConfig}
                enabled={config.services.supavisor}
                onSave={save}
              />
            )}
            {section === "network" && (
              <NetworkSection cluster={cluster}
                revision={configuration.data.revision}
                initial={cluster ? { ...config.network, studioPort: config.services.studio ? studioPort : 0 } : config.network}
                siteURL={config.general.siteUrl}
                onSave={save}
                onUploadTLS={(input) => uploadTLS.mutate(input)}
                tlsUploading={uploadTLS.isPending}
              />
            )}
            {section === "secrets" && (
              <SecretsSection projectName={binding?.id === projectId ? binding.name : undefined}
                projectId={projectId}
                projectUrl={
                  configuration.data.projectUrl ??
                  (config.general.domain
                    ? `https://${config.general.domain}`
                    : "")
                }
                anonKey={configuration.data.anonKey ?? ""}
              />
            )}
          </div>}
          <AlertDialog
            open={Boolean(pending)}
            onOpenChange={(open) => !open && setPending(undefined)}
          >
            <AlertDialogContent>
              <AlertDialogHeader>
                <AlertDialogTitle>
                  Apply configuration changes?
                </AlertDialogTitle>
                <AlertDialogDescription>
                  Review changes to {pending && sectionLabel(pending.section)} before applying them.
                </AlertDialogDescription>
              </AlertDialogHeader>
              {pending && (
                <div className="space-y-3 text-sm">
                  <div>
                    <strong>Changed settings</strong>
                    <ul className="mt-1 list-disc pl-5">
                      {pending.labels.map((label) => (
                        <li key={label}>{label}</li>
                      ))}
                    </ul>
                  </div>
                  <div>
                    <strong>Affected services</strong>
                    <p className="mt-1 text-muted-foreground">
                      {pending.services.join(", ") ||
                        "Configuration metadata only"}
                    </p>
                  </div>
                  <Badge variant="outline">
                    {pending.impact === "recreate"
                      ? "Runtime recreate required"
                      : pending.impact === "restart"
                        ? "Service restart required"
                        : pending.impact === "start"
                          ? "Service will be started"
                          : pending.impact === "stop"
                            ? "Service will be stopped"
                            : "No runtime restart expected"}
                  </Badge>
                </div>
              )}
              <AlertDialogFooter>
                <AlertDialogCancel>Keep editing</AlertDialogCancel>
                <AlertDialogAction
                  disabled={update.isPending} onClick={(event) => {
                  if (projectId.startsWith("ha.k3s-")) event.preventDefault()
                  if (pending) update.mutate(pending)
                }}
                >
                  {update.isPending ? "Applying…" : "Confirm and apply"}
                </AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
          <AlertDialog open={rotateOpen} onOpenChange={setRotateOpen}>
            <AlertDialogContent>
              <AlertDialogHeader>
                <AlertDialogTitle>Rotate database password?</AlertDialogTitle>
                <AlertDialogDescription>
                  Existing database clients will need the new password after
                  reconciliation. This action is audited and cannot be undone.
                </AlertDialogDescription>
              </AlertDialogHeader>
              <label
                htmlFor="rotate-admin-password"
                className="text-sm font-medium"
              >
                Administrator password
              </label>
              <Input
                id="rotate-admin-password"
                type="password"
                autoComplete="current-password"
                value={rotatePassword}
                onChange={(event) => setRotatePassword(event.target.value)}
              />
              <AlertDialogFooter>
                <AlertDialogCancel>Cancel</AlertDialogCancel>
                <AlertDialogAction
                  disabled={!rotatePassword || rotate.isPending}
                  onClick={() => rotate.mutate()}
                >
                  <RotateCw className="size-4" />
                  Confirm rotation
                </AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
        </main>
      </div>
    </section>
  );
}

function serviceImpact(
  _dirty: unknown,
  value: unknown,
  baseline: Services,
): PendingConfigurationSave["impact"] {
  if (
    !_dirty ||
    typeof _dirty !== "object" ||
    !value ||
    typeof value !== "object"
  )
    return "none";
  const current = value as Services;
  const changed = (Object.keys(current) as Array<keyof Services>).filter(
    (key) => baseline[key] !== current[key],
  );
  if (!changed.length) return "none";
  if (changed.some((key) => baseline[key] && !current[key])) return "stop";
  if (changed.some((key) => !baseline[key] && current[key])) return "start";
  return "recreate";
}

// Keep read-only installations out of the editable forms. In particular,
// never present a form default as a value read from a live cluster.
function ClusterSettingsView({ section, values }: { section: ConfigurationSection; values: Record<string, string> }) {
  const labels: Record<string, string> = {
    apiOrigin: "API URL", site: "Site URL", redirect: "Redirect URLs",
    fileLimit: "Maximum upload size (MiB)", verifyJWT: "Verify JWT",
    workerTimeoutMs: "Worker lifetime (ms)", memoryLimitMb: "Worker memory (MB)",
    "network.apiPort": "HTTPS port", "network.poolerPort": "Pooler port",
    "database.maxConnections": "Maximum connections", "database.sharedBuffers": "Shared buffers",
    "realtime.maxConnections": "Server connection setting", "realtime.databasePoolSize": "Database pool size",
    "realtime.logLevel": "Log level", "pooler.kind": "Connection pooler",
    "pooler.transactionPort": "Transaction port", "pooler.sessionPort": "Session port",
  };
  const fields: Record<ConfigurationSection, string[]> = {
    general: ["apiOrigin", "site", "redirect"],
    services: ["gateway", "database", "auth", "rest", "storage", "functions", "realtime"].map(k => "services." + k),
    storage: ["fileLimit"], functions: ["verifyJWT", "workerTimeoutMs", "memoryLimitMb"],
    realtime: ["realtime.maxConnections", "realtime.databasePoolSize", "realtime.logLevel"],
    network: ["apiOrigin", "network.apiPort", "network.poolerPort"],
    database: ["database.maxConnections", "database.sharedBuffers"],
    pooler: ["pooler.kind", "pooler.transactionPort", "pooler.sessionPort"],
    secrets: [],
  };
  const keys = fields[section].filter(k => values[k] !== undefined && values[k] !== "");
  if (!keys.length) return <Alert>These settings are unavailable through the read-only connection.</Alert>;
  return (
    <dl className="divide-y rounded-lg border px-5">
      {keys.map(key => (
        <div key={key} className="flex flex-wrap justify-between gap-3 py-4 text-sm">
          <dt className="font-medium capitalize">{labels[key] ?? key.slice("services.".length)}</dt>
          <dd className="break-all text-muted-foreground">
            {values[key] === "true" ? "Enabled" : values[key] === "false" ? "Disabled" : values[key]}
          </dd>
        </div>
      ))}
    </dl>
  );
}
