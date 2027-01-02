import { RouteLoadError } from "./RouteLoadError";
import { startWorkspaceRead } from "../api/workspace";
import { useQuery, type QueryClient } from "@tanstack/react-query";
import { LoginPage } from "../features/auth/LoginPage";
import { Navigate, createBrowserRouter, redirect } from "react-router-dom";
import { sessionQueryOptions, setupStatus } from "../api/session";

const loadAuthentication = () => import("../features/authentication/AuthenticationWorkspace");
const loadProjectLayout = () => import("../features/project/ProjectLayout");

function LoadingWorkspace() {
  return <div className="splash">Loading workspace…</div>;
}

function EntryGate() {
  const setup = useQuery(setupStatus);
  if (setup.isLoading)
    return <div className="splash">Starting Supabase Manager…</div>;
  if (setup.data?.required) return <Navigate to="/setup" replace />;
  if (setup.data?.loginRequired) return <Navigate to="/login" replace />;
  return <Navigate to="/projects" replace />;
}

const comingSoon = async () => ({ Component: (await loadProjectLayout()).ComingSoonPage });
const redirectToEmails = async () => ({ Component: (await loadAuthentication()).RetainedAuthenticationRedirect });

export function createAppRouter(client?: QueryClient) {
  return createBrowserRouter([
    { path: "/", element: <EntryGate /> },
    {
      path: "/setup",
      HydrateFallback: LoadingWorkspace,
      ErrorBoundary: RouteLoadError,
      lazy: async () => ({ Component: (await import("../features/auth/SetupPage")).SetupPage }),
    },
    {
      path: "/login",
      Component: LoginPage,
    },
    {
      HydrateFallback: LoadingWorkspace,
      ErrorBoundary: RouteLoadError,
      // Start the first session check in parallel with protected route code.
      // Keep subsequent refreshes and CSRF synchronization in the shared query.
      loader: async () => {
        if (!client || client.getQueryState(["session"])) return null;
        try {
          await client.fetchQuery({ ...sessionQueryOptions(), retry: false });
          return null;
        } catch {
          return redirect("/login");
        }
      },
      lazy: async () => ({ Component: (await import("./AppShell")).AuthenticatedShell }),
      children: [
        {
          path: "/projects",
          loader: startWorkspaceRead(client, "projects"),
          lazy: async () => ({ Component: (await import("../features/projects/ProjectsPage")).ProjectsPage }),
        },
        {
          path: "/nodes",
          lazy: async () => ({ Component: (await import("../features/nodes/NodesPage")).NodesPage }),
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
            { path: "table-editor", lazy: comingSoon },
            { path: "sql-editor", lazy: comingSoon },
            {
              path: "configuration",
              loader: startWorkspaceRead(client, "settings"),
              lazy: async () => ({ Component: (await import("../features/project/configuration/ConfigurationPage")).ConfigurationPage }),
            },
            {
              path: "functions",
              lazy: async () => ({ Component: (await import("../features/project/FunctionsWorkspace")).FunctionsWorkspace }),
              children: [
                {
                  index: true,
                  loader: startWorkspaceRead(client, "functions"),
                  lazy: async () => ({ Component: (await import("../features/project/FunctionsPage")).FunctionsPage }),
                },
                {
                  path: "secrets",
                  lazy: async () => ({ Component: (await import("../features/project/FunctionSecretsPage")).FunctionSecretsPage }),
                },
                {
                  path: ":functionName/logs",
                  lazy: async () => ({ Component: (await import("../features/project/FunctionLogsPage")).FunctionLogsPage }),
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
                  lazy: async () => ({ Component: (await import("../features/authentication/CaptchaPage")).CaptchaPage }),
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
