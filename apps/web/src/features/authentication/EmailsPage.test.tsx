import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { describe, expect, it, vi } from "vitest";
import { EmailsPage, emailNotifications, emailTemplates } from "./EmailsPage";
import type { AuthenticationWorkspaceContext } from "./AuthenticationWorkspace";
import type { Services } from "../../api/types";
import { defaultConfiguration } from "../projects/projectSchema";

const smtp = {
  enabled: false,
  host: "",
  port: 587,
  username: "",
  passwordSet: false,
  password: { action: "" as const },
  senderEmail: "",
  senderName: "",
};
const context: AuthenticationWorkspaceContext = {
  projectId: "bee",
  revision: 1,
  general: {
    domain: "bee.example.test",
    siteUrl: "https://bee.example.test",
    supabaseVersion: "2.0.0",
  },
  services: { auth: true } as Services,
  auth: { ...defaultConfiguration().auth, smtp },
  requestSave: vi.fn(),
};

describe("EmailsPage", () => {
  it("renders authentication and security template groups with navigable rows", async () => {
    const user = userEvent.setup();
    render(
      <QueryClientProvider client={new QueryClient()}>
        <MemoryRouter>
          <EmailsPage context={context} />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    expect(screen.getByRole("heading", { name: "Emails" })).toBeInTheDocument();
    expect(
      screen.getByRole("heading", { name: "Emails" }).closest("main"),
    ).toHaveClass("auth-emails-page");
    expect(screen.getByRole("tab", { name: "Templates" })).toBeInTheDocument();
    expect(
      screen.getByRole("link", { name: /Confirm sign up/i }),
    ).toHaveAttribute(
      "href",
      "/projects/bee/authentication/emails/confirm-signup",
    );
    expect(
      screen.getByRole("heading", { name: "Security" }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("heading", { name: "Authentication" }).closest("section"),
    ).toHaveClass("dashboard-section");
    expect(
      screen.getByRole("switch", {
        name: "Enable password changed notification",
      }),
    ).toHaveAttribute("aria-checked", "false");
    const save = screen.getByRole("button", { name: "Save changes" });
    expect(save).toBeDisabled();
    expect(save.closest(".auth-settings-card")).toHaveAttribute(
      "aria-label",
      "Security templates",
    );
    expect(screen.getByRole("link", { name: /Confirm sign up/i })).toHaveClass(
      "auth-template-row",
    );
  });

  it("shows an SMTP form and queues a dirty SMTP update through the workspace confirmation path", async () => {
    const user = userEvent.setup();
    const requestSave = vi.fn();
    render(
      <QueryClientProvider client={new QueryClient()}>
        <MemoryRouter>
          <EmailsPage
            context={{
              ...context,
              requestSave,
              auth: { ...context.auth, smtp: { ...smtp, enabled: true } },
            }}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    await user.click(screen.getByRole("tab", { name: "SMTP Settings" }));
    expect(
      screen.getByRole("switch", { name: "Enable custom SMTP" }),
    ).toBeInTheDocument();
    await user.type(
      screen.getByLabelText("Sender email address"),
      "no-reply@bee.example.test",
    );
    await user.type(screen.getByLabelText("Sender name"), "Bee");
    await user.type(screen.getByLabelText("Host"), "smtp.bee.example.test");
    await user.clear(screen.getByLabelText("Port number"));
    await user.type(screen.getByLabelText("Port number"), "465");
    await user.type(screen.getByLabelText("Username"), "bee");
    await user.type(screen.getByLabelText("Password"), "secret");
    await user.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(requestSave).toHaveBeenCalledTimes(1));
    expect(requestSave.mock.calls[0][0]).toMatchObject({
      section: "smtp",
      value: {
        enabled: true,
        host: "smtp.bee.example.test",
        port: 465,
        senderEmail: "no-reply@bee.example.test",
      },
    });
  });

  it("asks before discarding dirty SMTP fields while changing tabs", async () => {
    const user = userEvent.setup();
    render(
      <QueryClientProvider client={new QueryClient()}>
        <MemoryRouter>
          <EmailsPage
            context={{
              ...context,
              auth: { ...context.auth, smtp: { ...smtp, enabled: true } },
            }}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    await user.click(screen.getByRole("tab", { name: "SMTP Settings" }));
    await user.type(screen.getByLabelText("Host"), "smtp.bee.example.test");
    await user.click(screen.getByRole("tab", { name: "Templates" }));
    expect(screen.getByRole("alertdialog")).toHaveTextContent(
      "Discard SMTP changes?",
    );
    await user.click(screen.getByRole("button", { name: "Discard changes" }));
    expect(
      screen.getByRole("link", { name: /Confirm sign up/i }),
    ).toBeInTheDocument();
  });
});

it.each([0, 1, 2, 3])("keeps SMTP and every template route available with legacy mailer field mask %s", async (mask) => {
  const user = userEvent.setup();
  const styles = readFileSync(resolve(process.cwd(), "src/styles.css"), "utf8");
  expect(styles).toMatch(/\.auth-template-row > svg\s*\{[^}]*margin-left:\s*auto;/);
  const mailer = context.auth.mailer;
  const partial = mask === 0 ? undefined : {
    templates: mask & 1 ? { invite: mailer.templates.invite } : undefined,
    notifications: mask & 2 ? { passwordChanged: { enabled: true } } : undefined,
  };
  const requestSave = vi.fn();
  const legacy = { ...context, requestSave, auth: { ...context.auth, mailer: partial } } as unknown as AuthenticationWorkspaceContext;
  render(<QueryClientProvider client={new QueryClient()}><MemoryRouter>
    <EmailsPage context={legacy} />
  </MemoryRouter></QueryClientProvider>);

  for (const [key, , title] of [...emailTemplates, ...emailNotifications]) {
    const link = screen.getByRole("link", { name: new RegExp(`^${title}`, "i") });
    expect(link).toHaveAttribute("href", `/projects/bee/authentication/emails/${key}`);
    const row = link.closest(".auth-template-row");
    expect(row).toBeInTheDocument();
    expect(row?.querySelector(":scope > svg")).toHaveAttribute("aria-hidden", "true");
  }
  for (const [, field, title] of emailNotifications) {
    const toggle = screen.getByRole("switch", { name: `Enable ${title.toLowerCase()} notification` });
    expect(toggle).toHaveAttribute("aria-checked", String(Boolean(mask & 2) && field === "passwordChanged"));
  }
  await user.click(screen.getByRole("tab", { name: "SMTP Settings" }));
  expect(screen.getByRole("switch", { name: "Enable custom SMTP" })).toBeVisible();
  expect(requestSave).not.toHaveBeenCalled();
});
