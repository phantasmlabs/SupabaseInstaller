import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { ConfigurationPage } from "./configuration/ConfigurationPage";
import { defaultConfiguration } from "../projects/projectSchema";
import {
  AuthenticationWorkspace,
  EmailsRoute,
  SignInProvidersRoute,
} from "../authentication/AuthenticationWorkspace";

it("renders the installed server configuration workspace from the redacted snapshot", async () => {
  const configuration = defaultConfiguration("LIGHTWEIGHT");
  configuration.general = {
    domain: "bee.example.com",
    siteUrl: "https://example.com",
    supabaseVersion: "self-hosted/v0.8.0",
  };
  vi.stubGlobal(
    "fetch",
    vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            projectId: "bee",
            revision: 4,
            lastGoodRevision: 4,
            configuration,
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
    ),
  );
  render(
    <QueryClientProvider
      client={
        new QueryClient({ defaultOptions: { queries: { retry: false } } })
      }
    >
      <MemoryRouter
        initialEntries={["/projects/bee/configuration?section=database"]}
      >
        <Routes>
          <Route
            path="/projects/:projectId/configuration"
            element={<ConfigurationPage />}
          />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  expect(
    await screen.findByText("Database", {
      selector: '[data-slot="card-title"]',
    }),
  ).toBeVisible();
  expect(screen.getByLabelText("Maximum connections")).toBeVisible();
  const settings = screen.getByRole("navigation", {
    name: "Project settings navigation",
  });
  expect(within(settings).getAllByRole("link")).toHaveLength(9);
  expect(
    within(settings).getByRole("heading", { name: "Project Settings" }),
  ).toBeVisible();
  expect(
    within(settings).getByRole("heading", { name: "PROJECT" }),
  ).toBeVisible();
  expect(
    within(settings).getByRole("heading", { name: "INFRASTRUCTURE" }),
  ).toBeVisible();
  expect(
    within(settings).getByRole("link", { name: "Database" }),
  ).toHaveAttribute("aria-current", "page");
  expect(
    within(settings).getByRole("link", { name: "API & Secrets" }),
  ).toHaveAttribute("href", "/projects/bee/configuration?section=secrets");
});

it("shows the General server controls and enables saving after a domain change", async () => {
  const user = userEvent.setup();
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => new Response(JSON.stringify(redactedSnapshot()), { status: 200 })),
  );

  renderConfiguration();

  const siteUrl = await screen.findByLabelText("Server base domain");
  expect(screen.getByLabelText("Public project hostname")).toHaveValue(
    "bee.example.com",
  );
  expect(screen.getByLabelText("Project URL")).toHaveValue(
    "https://bee.example.com",
  );
  expect(screen.getByRole("button", { name: "Save General" })).toBeDisabled();

  await user.clear(siteUrl);
  await user.type(siteUrl, "https://edited.example.com");

  expect(screen.getByRole("button", { name: "Save General" })).toBeEnabled();
});

it("uploads a named TLS certificate from Server Settings without placing PEM in JSON configuration", async () => {
  const user = userEvent.setup();
  const fetchMock = vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === "PATCH")
      return new Response(
        JSON.stringify({ projectId: "bee", operationId: "tls-op", revision: 5 }),
        { status: 202 },
      );
    return new Response(JSON.stringify(redactedSnapshot()), { status: 200 });
  });
  vi.stubGlobal("fetch", fetchMock);

  renderConfiguration("network");

  const name = await screen.findByLabelText("Certificate name");
  await user.clear(name);
  await user.type(name, "platform-origin");
  await user.upload(
    screen.getByLabelText("Certificate (.pem or .crt)"),
    new File(["certificate-pem"], "certificate.pem", { type: "application/x-pem-file" }),
  );
  await user.upload(
    screen.getByLabelText("Private key (.key or .pem)"),
    new File(["private-key-pem"], "private-key.pem", { type: "application/x-pem-file" }),
  );
  const upload = screen.getByRole("button", { name: "Save TLS settings" });
  expect(upload).toBeEnabled();
  await user.click(upload);

  await waitFor(() =>
    expect(
      fetchMock.mock.calls.some(
        ([path, init]) =>
          String(path).endsWith("/configuration/network/tls") &&
          (init as RequestInit | undefined)?.method === "PATCH",
      ),
    ).toBe(true),
  );
  const [, request] = fetchMock.mock.calls.find(
    ([path, init]) =>
      String(path).endsWith("/configuration/network/tls") &&
      (init as RequestInit | undefined)?.method === "PATCH",
  ) as [string, RequestInit];
  expect(request.method).toBe("PATCH");
  expect(request.body).toBeInstanceOf(FormData);
  const body = request.body as FormData;
  expect(body.get("certificateName")).toBe("platform-origin");
  expect(body.get("certificate")).toBeInstanceOf(File);
  expect(body.get("privateKey")).toBeInstanceOf(File);
});

it("persists a TLS certificate name from Server Settings without certificate files", async () => {
  const user = userEvent.setup();
  const fetchMock = vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === "PATCH") {
      return new Response(
        JSON.stringify({ projectId: "bee", operationId: "tls-name-op", revision: 5 }),
        { status: 202 },
      );
    }
    return new Response(JSON.stringify(redactedSnapshot()), { status: 200 });
  });
  vi.stubGlobal("fetch", fetchMock);

  renderConfiguration("network");

  const name = await screen.findByLabelText("Certificate name");
  await user.clear(name);
  await user.type(name, "platform-origin");
  const save = screen.getByRole("button", { name: "Save TLS settings" });
  expect(save).toBeEnabled();
  await user.click(save);

  await waitFor(() =>
    expect(
      fetchMock.mock.calls.some(
        ([path, init]) =>
          String(path).endsWith("/configuration/network/tls") &&
          (init as RequestInit | undefined)?.method === "PATCH",
      ),
    ).toBe(true),
  );
  const [, request] = fetchMock.mock.calls.find(
    ([path, init]) =>
      String(path).endsWith("/configuration/network/tls") &&
      (init as RequestInit | undefined)?.method === "PATCH",
  ) as [string, RequestInit];
  const body = request.body as FormData;
  expect(body.get("certificateName")).toBe("platform-origin");
  expect(body.get("certificate")).toBeNull();
  expect(body.get("privateKey")).toBeNull();
});

it("shows the normalized TLS file names without duplicating a domain label", async () => {
  const user = userEvent.setup();
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => new Response(JSON.stringify(redactedSnapshot()), { status: 200 })),
  );
  renderConfiguration("network");

  const name = await screen.findByLabelText("Certificate name");
  await user.clear(name);
  await user.type(name, "cloudflare-origin-example");

  expect(
    screen.getByText("/etc/nginx/ssl/cloudflare-origin-example.pem"),
  ).toBeInTheDocument();
  expect(
    screen.getByText("/etc/nginx/ssl/cloudflare-origin-example.key"),
  ).toBeInTheDocument();
});

function redactedSnapshot(
  domain = "bee.example.com",
  siteUrl = "https://example.com",
) {
  const configuration = defaultConfiguration("LIGHTWEIGHT");
  configuration.general = {
    domain,
    siteUrl,
    supabaseVersion: "self-hosted/v0.8.0",
  };
  const redacted = JSON.parse(
    JSON.stringify(configuration),
  ) as typeof configuration;
  delete (redacted.auth as unknown as { redirectUrls?: string[] }).redirectUrls;
  delete (redacted.auth as unknown as { oauth?: Record<string, unknown> }).oauth
    ?.google;
  delete (redacted.auth.phone as unknown as { provider?: string }).provider;
  delete (redacted.auth.phone as unknown as { fields?: Record<string, string> })
    .fields;
  delete (redacted.functions as unknown as { variables?: unknown[] }).variables;
  delete (redacted.database as unknown as { extensions?: string[] }).extensions;
  return {
    projectId: "bee",
    revision: 4,
    lastGoodRevision: 4,
    configuration: redacted,
  };
}

function renderConfiguration(section = "general") {
  return render(
    <QueryClientProvider
      client={
        new QueryClient({ defaultOptions: { queries: { retry: false } } })
      }
    >
      <MemoryRouter
        initialEntries={[`/projects/bee/configuration?section=${section}`]}
      >
        <Routes>
          <Route
            path="/projects/:projectId/configuration"
            element={<ConfigurationPage />}
          />
          <Route
            path="/projects/:projectId/authentication"
            element={<AuthenticationWorkspace />}
          >
            <Route
              path="sign-in-providers"
              element={<SignInProvidersRoute />}
            />
            <Route path="emails" element={<EmailsRoute />} />
          </Route>
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

it("keeps dirty input when preview is dismissed with Keep editing", async () => {
  const user = userEvent.setup();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "PATCH")
        return new Response(
          JSON.stringify({
            projectId: "bee",
            operationId: "op-1",
            revision: 5,
          }),
          { status: 202 },
        );
      return new Response(JSON.stringify(redactedSnapshot()), { status: 200 });
    }),
  );
  renderConfiguration();
  const siteUrl = await screen.findByLabelText("Server base domain");
  await user.clear(siteUrl);
  await user.type(siteUrl, "https://edited.example.com");
  await user.click(screen.getByRole("button", { name: "Save General" }));
  expect(await screen.findByRole("alertdialog")).toBeVisible();
  await user.click(screen.getByRole("button", { name: "Keep editing" }));
  expect(screen.getByLabelText("Server base domain")).toHaveValue(
    "https://edited.example.com",
  );
  expect(screen.getByLabelText("Public project hostname")).toHaveValue(
    "bee.example.com",
  );
  expect(screen.getByLabelText("Public project hostname")).toHaveAttribute(
    "aria-readonly",
    "true",
  );
});

it.each(["edited", "draft-42", "production"])("preserves a dirty %s domain on 409 and only Reload resets it", async (label) => {
  const user = userEvent.setup();
  let getCount = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "PATCH")
        return new Response(
          JSON.stringify({
            error: { code: "CONFIGURATION_STALE", message: "stale" },
          }),
          { status: 409 },
        );
      getCount += 1;
      return new Response(
        JSON.stringify(
          redactedSnapshot(
            getCount > 1 ? "bee.server.example.com" : "bee.example.com",
            getCount > 1 ? "https://server.example.com" : "https://example.com",
          ),
        ),
        { status: 200 },
      );
    }),
  );
  renderConfiguration();
  const siteUrl = await screen.findByLabelText("Server base domain");
  await user.clear(siteUrl);
  await user.type(siteUrl, `https://${label}.example.com`);
  await user.click(screen.getByRole("button", { name: "Save General" }));
  await user.click(screen.getByRole("button", { name: "Confirm and apply" }));
  expect(
    await screen.findByText(
      "This configuration is stale. Your dirty fields are preserved.",
    ),
  ).toBeVisible();
  expect(screen.getByLabelText("Server base domain")).toHaveValue(
    `https://${label}.example.com`,
  );
  await user.click(screen.getByRole("button", { name: "Reload" }));
  await waitFor(() =>
    expect(screen.getByLabelText("Server base domain")).toHaveValue(
      "https://server.example.com",
    ),
  );
  expect(screen.getByLabelText("Public project hostname")).toHaveValue(
    "bee.server.example.com",
  );
});

it("renders authoritative API field errors", async () => {
  const user = userEvent.setup();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "PATCH")
        return new Response(
          JSON.stringify({
            error: {
              code: "INVALID_CONFIGURATION",
              message: "invalid",
              fields: { siteUrl: "Server base domain is already used" },
            },
          }),
          { status: 422 },
        );
      return new Response(JSON.stringify(redactedSnapshot()), { status: 200 });
    }),
  );
  renderConfiguration();
  const siteUrl = await screen.findByLabelText("Server base domain");
  await user.clear(siteUrl);
  await user.type(siteUrl, "https://edited.example.com");
  await user.click(screen.getByRole("button", { name: "Save General" }));
  await user.click(screen.getByRole("button", { name: "Confirm and apply" }));
  expect(
    await screen.findByText(
      /siteUrl: Server base domain is already used/,
    ),
  ).toBeVisible();
  expect(screen.getByLabelText("Server base domain")).toHaveAttribute(
    "aria-invalid",
    "true",
  );
  expect(
    screen.getByText("Server base domain is already used"),
  ).toBeVisible();
});

it.each([
  ["auth", "Sign In / Providers"],
  ["oauth", "Sign In / Providers"],
  ["smtp", "Emails"],
] as const)(
  "redirects legacy %s configuration routes to the Authentication workspace",
  async (section, heading) => {
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(JSON.stringify(redactedSnapshot()), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          }),
      ),
    );
    renderConfiguration(section);
    expect(await screen.findByRole("heading", { name: heading })).toBeVisible();
    expect(
      screen.getByRole("navigation", { name: "Authentication navigation" }),
    ).toBeVisible();
  },
);

it("closes only public dependents when Gateway is disabled", async () => {
  const user = userEvent.setup();
  vi.stubGlobal("PointerEvent", MouseEvent);
  let patchBody = "";
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "PATCH") {
        patchBody = String(init.body);
        return new Response(
          JSON.stringify({
            projectId: "bee",
            operationId: "op-services",
            revision: 5,
          }),
          { status: 202 },
        );
      }
      const snapshot = redactedSnapshot();
      snapshot.configuration.services = {
        ...defaultConfiguration("FULL").services,
        supavisor: true,
        logs: true,
        vector: true,
        directDb: true,
      };
      return new Response(JSON.stringify(snapshot), { status: 200 });
    }),
  );
  renderConfiguration("services");
  await user.click(
    await screen.findByRole("switch", { name: "Envoy Gateway" }),
  );
  expect(screen.getByRole("switch", { name: "Auth" })).toHaveAttribute(
    "data-unchecked",
  );
  expect(screen.getByRole("switch", { name: "PostgREST" })).toHaveAttribute(
    "data-unchecked",
  );
  expect(screen.getByRole("switch", { name: "Supavisor" })).toHaveAttribute(
    "data-checked",
  );
  expect(
    screen.getByRole("switch", { name: "Logs / Logflare" }),
  ).toHaveAttribute("data-checked");
  expect(
    screen.getByRole("switch", { name: "Direct PostgreSQL port" }),
  ).toHaveAttribute("data-checked");
  expect(screen.getByRole("switch", { name: "postgres-meta" })).toHaveAttribute(
    "data-checked",
  );
  await user.click(screen.getByRole("button", { name: "Save Services" }));
  await user.click(screen.getByRole("button", { name: "Confirm and apply" }));
  await waitFor(() => expect(patchBody).toContain('"postgresMeta":true'));
});

it("enables Studio with Gateway and postgres-meta, then persists the closure", async () => {
  const user = userEvent.setup();
  let patchBody = "";
  vi.stubGlobal("PointerEvent", MouseEvent);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "PATCH") {
        patchBody = String(init.body);
        return new Response(
          JSON.stringify({
            projectId: "bee",
            operationId: "op-studio",
            revision: 5,
          }),
          { status: 202 },
        );
      }
      const snapshot = redactedSnapshot();
      snapshot.configuration.services = {
        ...defaultConfiguration("LIGHTWEIGHT").services,
        gateway: false,
        studio: false,
        postgresMeta: false,
      };
      return new Response(JSON.stringify(snapshot), { status: 200 });
    }),
  );
  renderConfiguration("services");
  await user.click(await screen.findByRole("switch", { name: "Studio" }));
  expect(screen.getByRole("switch", { name: "Envoy Gateway" })).toHaveAttribute(
    "data-checked",
  );
  expect(screen.getByRole("switch", { name: "postgres-meta" })).toHaveAttribute(
    "data-checked",
  );
  await user.click(screen.getByRole("button", { name: "Save Services" }));
  await user.click(screen.getByRole("button", { name: "Confirm and apply" }));
  await waitFor(() => expect(patchBody).toContain('"gateway":true'));
  expect(patchBody).toContain('"postgresMeta":true');
});

it("does not submit Services when a toggle is returned to its baseline", async () => {
  const user = userEvent.setup();
  let patchCount = 0;
  vi.stubGlobal("PointerEvent", MouseEvent);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "PATCH") patchCount += 1;
      return new Response(JSON.stringify(redactedSnapshot()), {
        status: init?.method === "PATCH" ? 202 : 200,
      });
    }),
  );
  renderConfiguration("services");
  const directDb = await screen.findByRole("switch", {
    name: "Direct PostgreSQL port",
  });
  await user.click(directDb);
  expect(screen.getByRole("button", { name: "Save Services" })).toBeEnabled();
  await user.click(directDb);
  expect(screen.getByRole("button", { name: "Save Services" })).toBeDisabled();
  expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
  expect(patchCount).toBe(0);
});

it("keeps postgres-meta when Studio is disabled and persists the independent intent", async () => {
  const user = userEvent.setup();
  let patchBody = "";
  vi.stubGlobal("PointerEvent", MouseEvent);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "PATCH") {
        patchBody = String(init.body);
        return new Response(
          JSON.stringify({
            projectId: "bee",
            operationId: "op-studio-off",
            revision: 5,
          }),
          { status: 202 },
        );
      }
      const snapshot = redactedSnapshot();
      snapshot.configuration.services = {
        ...defaultConfiguration("LIGHTWEIGHT").services,
        gateway: true,
        studio: true,
        postgresMeta: true,
      };
      return new Response(JSON.stringify(snapshot), { status: 200 });
    }),
  );
  renderConfiguration("services");
  await user.click(await screen.findByRole("switch", { name: "Studio" }));
  expect(screen.getByRole("switch", { name: "postgres-meta" })).toHaveAttribute(
    "data-checked",
  );
  await user.click(screen.getByRole("button", { name: "Save Services" }));
  await user.click(screen.getByRole("button", { name: "Confirm and apply" }));
  await waitFor(() => expect(patchBody).toContain('"studio":false'));
  expect(patchBody).toContain('"postgresMeta":true');
});

it.each([
  [
    "general",
    "Server base domain",
    "https://edited.example.com",
    "Save General",
  ],
  ["network", "Gateway", "Kong (advanced)", "Save Gateway & Network"],
  ["pooler", "Pool size", "21", "Save Connection Pooler"],
] as const)(
  "renders metadata-only preview for disabled %s owner after editing",
  async (section, field, value, saveLabel) => {
    const user = userEvent.setup();
    vi.stubGlobal("PointerEvent", MouseEvent);
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        const snapshot = redactedSnapshot();
        snapshot.configuration.services = {
          ...defaultConfiguration("LIGHTWEIGHT").services,
          gateway: false,
          auth: false,
          studio: false,
          supavisor: false,
        };
        return new Response(JSON.stringify(snapshot), { status: 200 });
      }),
    );
    renderConfiguration(section);
    if (section === "network") {
      const gateway = await screen.findByRole("combobox", { name: "Gateway" });
      await user.click(gateway);
      await waitFor(() => expect(screen.getByRole("listbox")).toBeVisible());
      await user.click(screen.getByText("Kong (advanced)"));
    } else {
      const control = await screen.findByLabelText(field);
      await user.clear(control);
      await user.type(control, value);
    }
    await user.click(screen.getByRole("button", { name: saveLabel }));
    expect(
      await screen.findByText("Configuration metadata only"),
    ).toBeVisible();
    expect(screen.getByText("No runtime restart expected")).toBeVisible();
  },
);

it.each([
  ["general", "General"], ["secrets", "API & Secrets"], ["services", "Services"],
  ["database", "Database"], ["storage", "Storage"], ["realtime", "Realtime"],
  ["functions", "Functions"], ["pooler", "Connection Pooler"], ["network", "Gateway & Network"],
] as const)("isolates the active configuration section for %s", async (section, label) => {
  vi.stubGlobal("fetch", vi.fn(async () => Response.json(redactedSnapshot())));
  renderConfiguration(section);
  const navigation = await screen.findByRole("navigation", { name: "Project settings navigation" });
  expect(navigation.querySelectorAll('[aria-current="page"]')).toHaveLength(1);
  const current = within(navigation).getByRole("link", { name: label });
  expect(current).toHaveAttribute("aria-current", "page");
  expect(current).toHaveAttribute("href", `/projects/bee/configuration${section === "general" ? "" : `?section=${section}`}`);
  // Navigation is available while the selected section is still fetching.
  await waitFor(() => expect(screen.queryByText("Loading")).not.toBeInTheDocument());
  const forms = document.querySelectorAll('form[id^="configuration-"]');
  expect([...forms].map((form) => form.id)).toEqual(section === "secrets" ? [] : [`configuration-${section}-form`]);
});
