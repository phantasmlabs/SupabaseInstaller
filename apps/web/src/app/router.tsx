import { loadCaptcha, loadClusterProject, loadFunctions, loadLogs, loadSecrets } from './projectTabs'
import { useQuery } from "@tanstack/react-query";
import { Navigate, createBrowserRouter } from "react-router-dom";
import { apiFetch } from "../api/client";

const loadAuthentication = () => import("../features/authentication/AuthenticationWorkspace");
const loadProjectLayout = () => import("../features/project/ProjectLayout");

function LoadingWorkspace() {
  return <div className="splash">Loading workspace…</div>;
}

function EntryGate() {
  const setup = useQuery({
    queryKey: ["setup-status"],
    queryFn: () => apiFetch<{ required: boolean }>("/api/setup/status"),
  });
  if (setup.isLoading)
    return <div className="splash">Starting Supabase Manager…</div>;
  if (setup.data?.required) return <Navigate to="/setup" replace />;
  return <Navigate to="/projects" replace />;
}

const comingSoon = async () => ({ Component: (await loadProjectLayout()).ComingSoonPage });
const redirectToEmails = async () => ({ Component: (await loadAuthentication()).RetainedAuthenticationRedirect });

export function createAppRouter() {
  return createBrowserRouter([
    { path: "/", element: <EntryGate /> },
    {
      path: "/setup",
      HydrateFallback: LoadingWorkspace,
      lazy: async () => ({ Component: (await import("../features/auth/SetupPage")).SetupPage }),
    },
    {
      path: "/login",
      HydrateFallback: LoadingWorkspace,
      lazy: async () => ({ Component: (await import("../features/auth/LoginPage")).LoginPage }),
    },
    {
      HydrateFallback: LoadingWorkspace,
      lazy: async () => ({ Component: (await import("./AppShell")).AuthenticatedShell }),
      children: [
        {
          path: "/projects",
          lazy: async () => ({ Component: (await import("../features/projects/ProjectsPage")).ProjectsPage }),
        },
        {
          path: "/aliyun",
          lazy: async () => ({ Component: (await import("../features/aliyun/AliyunPage")).AliyunPage }),
        },
        {
          path: "/ha/nodes",
          lazy: async () => ({ Component: (await import("../features/ha/HANodesPage")).HANodesPage }),
        },
        {
          path: "/ha/clusters/:allocationId",
          lazy: async () => ({ Component: (await loadClusterProject()).HAClustersPage }),
        },
        {
          path: "/ha/capacity",
          lazy: async () => ({ Component: (await loadClusterProject()).CapacityProject }),
        },
        {
          path: "/ha/recovery/:recoveryId",
          lazy: async () => ({ Component: (await loadClusterProject()).RecoveryProject }),
        },
        {
          path: "/ha/clusters",
          lazy: async () => ({ Component: (await loadClusterProject()).HAClustersPage }),
        },
        {
          path: "/ha/backups",
          lazy: async () => ({ Component: (await import("../features/ha/HABackupsPage")).HABackupsPage }),
        },
        {
          path: "/ha/preflight",
          lazy: async () => ({ Component: (await import("../features/ha/PreflightPage")).PreflightPage }),
        },
        {
          path: "/settings",
          lazy: async () => ({ Component: (await import("../features/settings/ManagerSettingsPage")).ManagerSettingsPage }),
        },
        {
          path: "/projects/new",
          lazy: async () => ({ Component: (await import("../features/projects/NewProjectPage")).NewProjectPage }),
        },
        {
          path: "/projects/:projectId",
          lazy: async () => ({ Component: (await loadProjectLayout()).ProjectLayout }),
          children: [
            { index: true, element: <Navigate to="overview" replace /> },
            {
              path: "overview",
              lazy: async () => ({ Component: (await import("../features/project/OverviewPage")).OverviewPage }),
            },
            { path: "storage", lazy: async () => ({ Component: (await import("../features/project/StudioLink")).StudioRedirect }) },
            { path: "infrastructure", lazy: comingSoon },
            { path: "table-editor", lazy: comingSoon },
            { path: "sql-editor", lazy: comingSoon },
            {
              path: "configuration",
              lazy: async () => ({ Component: (await import("../features/project/configuration/ConfigurationPage")).ConfigurationPage }),
            },
            {
              path: "functions",
              lazy: async () => ({ Component: (await import("../features/project/FunctionsWorkspace")).FunctionsWorkspace }),
              children: [
                {
                  index: true,
                  lazy: async () => ({ Component: (await loadFunctions()).FunctionsPage }),
                },
                {
                  path: "secrets",
                  lazy: async () => ({ Component: (await loadSecrets()).FunctionSecretsPage }),
                },
                {
                  path: ":functionName/logs",
                  lazy: async () => ({ Component: (await loadLogs()).FunctionLogsPage }),
                },
              ],
            },
            {
              path: "authentication",
              lazy: async () => ({ Component: (await loadAuthentication()).AuthenticationWorkspace }),
              children: [
                { index: true, element: <Navigate to="emails" replace /> },
                { path: "users", lazy: async () => ({ Component: (await import("../features/project/StudioLink")).StudioRedirect }) },
                {
                  path: "oauth-apps",
                  lazy: redirectToEmails,
                },
                {
                  path: "sign-in-providers",
                  lazy: async () => ({ Component: (await loadAuthentication()).SignInProvidersRoute }),
                },
                {
                  path: "emails",
                  lazy: async () => ({ Component: (await loadAuthentication()).EmailsRoute }),
                },
                {
                  path: "emails/:templateKey",
                  lazy: async () => ({ Component: (await loadAuthentication()).EmailTemplateEditorRoute }),
                },
                {
                  path: "captcha",
                  lazy: async () => ({ Component: (await loadCaptcha()).CaptchaPage }),
                },
                {
                  path: "rate-limits",
                  lazy: async () => ({ Component: (await loadAuthentication()).RateLimitsRoute }),
                },
                {
                  path: "multi-factor",
                  lazy: async () => ({ Component: (await loadAuthentication()).MultiFactorRoute }),
                },
                {
                  path: "url-configuration",
                  lazy: async () => ({ Component: (await loadAuthentication()).URLConfigurationRoute }),
                },
              ],
            },
            { path: "logs", lazy: comingSoon },
            {
              path: "backups",
              lazy: async () => ({ Component: (await import("../features/project/BackupsPage")).BackupsPage }),
            },
            { path: "advisors", lazy: comingSoon },
            { path: "observability", lazy: comingSoon },
            { path: "integrations", lazy: comingSoon },
            { path: "*", element: <NotFoundPage /> },
          ],
        },
        { path: "*", element: <NotFoundPage /> },
      ],
    },
  ]);
}

export function NotFoundPage() {
  return (
    <main className="page">
      <h1>Page not found</h1>
      <p className="muted">The requested Manager page does not exist.</p>
    </main>
  );
}
