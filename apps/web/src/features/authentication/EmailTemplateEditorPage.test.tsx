import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { describe, expect, it, vi } from "vitest";
import { EmailTemplateEditorPage } from "./EmailTemplateEditorPage";
import type { AuthenticationWorkspaceContext } from "./AuthenticationWorkspace";
import type { Services } from "../../api/types";
import { emailNotifications, emailTemplates } from "./EmailsPage";
import { defaultMailerConfiguration } from "../projects/projectSchema";

const defaults = defaultMailerConfiguration();
const context = {
  projectId: "bee",
  revision: 3,
  general: {
    domain: "bee.example.test",
    siteUrl: "https://bee.example.test",
    supabaseVersion: "2.0.0",
  },
  services: { auth: true } as Services,
  requestSave: vi.fn(),
  auth: {
    mailer: {
      ...defaults,
      templates: {
        ...defaults.templates,
        confirmation: {
          subject: "Confirm your email address",
          body: "<h1>Confirm your email address</h1>",
        },
      },
    },
  },
} as unknown as AuthenticationWorkspaceContext;

describe("EmailTemplateEditorPage", () => {
  it("uses explicit template layout hooks instead of page spacing utilities", () => {
    render(
      <MemoryRouter>
        <EmailTemplateEditorPage context={context} templateKey="confirm-signup" />
      </MemoryRouter>,
    );

    expect(screen.getByRole("heading", { name: "Confirm sign up" }).closest("main")).not.toHaveClass(
      "space-y-10",
    );
    expect(screen.getByRole("heading", { name: "Template" }).closest("section")).toHaveClass(
      "auth-template-section",
    );
  });

  it("edits the visible source template and persists its HTML body", async () => {
    const user = userEvent.setup();
    const requestSave = vi.fn();
    render(
      <MemoryRouter>
        <EmailTemplateEditorPage
          context={{ ...context, requestSave }}
          templateKey="confirm-signup"
        />
      </MemoryRouter>,
    );
    expect(screen.getByRole("link", { name: "Docs" })).toHaveAttribute(
      "href",
      expect.stringContaining("/auth-email-templates"),
    );
    expect(screen.getByLabelText("HTML body")).toBeInTheDocument();
    await user.clear(screen.getByLabelText("HTML body"));
    await user.type(screen.getByLabelText("HTML body"), "<h1>Welcome</h1>");
    await user.click(screen.getByRole("button", { name: "Save changes" }));
    expect(requestSave).toHaveBeenCalledWith(
      expect.objectContaining({
        value: expect.objectContaining({
          mailer: expect.objectContaining({
            templates: expect.objectContaining({
              confirmation: expect.objectContaining({
                body: "<h1>Welcome</h1>",
              }),
            }),
          }),
        }),
      }),
    );
  });

  it("switches between source and the current HTML preview, then resets", async () => {
    const user = userEvent.setup();
    render(
      <MemoryRouter>
        <EmailTemplateEditorPage
          context={context}
          templateKey="confirm-signup"
        />
      </MemoryRouter>,
    );
    await user.click(screen.getByRole("button", { name: "Preview" }));
    expect(screen.getByTitle("Email template preview")).toHaveAttribute(
      "sandbox",
    );
    expect(screen.getByTitle("Email template preview")).toHaveAttribute(
      "srcdoc",
      "<h1>Confirm your email address</h1>",
    );
    await user.click(screen.getByRole("button", { name: "Source" }));
    await user.click(screen.getByRole("button", { name: "Reset template" }));
    expect(screen.getByLabelText("HTML body")).toHaveValue(
      defaults.templates.confirmation.body,
    );
  });

  it("does not save notification configuration before an explicit edit and save", () => {
    const requestSave = vi.fn();
    render(
      <MemoryRouter>
        <EmailTemplateEditorPage
          context={{ ...context, requestSave }}
          templateKey="password-changed"
        />
      </MemoryRouter>,
    );
    expect(
      screen.getByRole("switch", { name: "Enable notification" }),
    ).toBeInTheDocument();
    expect(
      screen
        .getAllByRole("button", { name: "Save changes" })
        .every((button) => button.hasAttribute("disabled")),
    ).toBe(true);
    expect(requestSave).not.toHaveBeenCalled();
  });
});

it.each([...emailTemplates, ...emailNotifications])(
  "resolves legacy mailer data and switches cleanly to %s at the same revision",
  async (key, field, title) => {
    const requestSave = vi.fn();
    const user = userEvent.setup();
    const legacy = {
      ...context,
      requestSave,
      auth: { ...context.auth, mailer: undefined },
    } as unknown as AuthenticationWorkspaceContext;
    const editor = (templateKey: typeof key | "confirm-signup") =>
      <MemoryRouter><EmailTemplateEditorPage context={legacy} templateKey={templateKey} /></MemoryRouter>;
    const view = render(editor("confirm-signup"));
    fireEvent.change(screen.getByLabelText("Subject"), { target: { value: "Unsaved subject" } });
    view.rerender(editor(key));
    if (key === "confirm-signup") view.rerender(
      <MemoryRouter><EmailTemplateEditorPage context={{ ...legacy, projectId: "pine" }} templateKey={key} /></MemoryRouter>,
    );

    const expected = field in defaults.templates
      ? defaults.templates[field as keyof typeof defaults.templates]
      : defaults.notifications[field as keyof typeof defaults.notifications].template;
    expect(screen.getByRole("heading", { name: title })).toBeVisible();
    expect(screen.getByLabelText("Subject")).toHaveValue(expected.subject);
    expect(screen.getByLabelText("HTML body")).toHaveValue(expected.body);
    expect(screen.getByRole("link", { name: "Emails" })).toHaveAttribute(
      "href", `/projects/${key === "confirm-signup" ? "pine" : "bee"}/authentication/emails`,
    );
    await user.click(screen.getByRole("button", { name: "Preview" }));
    expect(screen.getByTitle("Email template preview")).toHaveAttribute("sandbox", "");
    expect(screen.getByTitle("Email template preview")).toHaveAttribute("srcdoc", expected.body);
    await user.click(screen.getByRole("button", { name: "Source" }));
    expect(screen.getByLabelText("HTML body")).toHaveValue(expected.body);
    expect(requestSave).not.toHaveBeenCalled();
  },
);

it.each([
  ["Subject", "{{ .Token }}", 0, 0],
  ["Subject", "{{ .SiteURL }}", 2, 5],
  ["HTML body", "{{ .ConfirmationURL }}", 0, 3],
  ["HTML body", "{{ .Email }}", 6, 6],
  ["HTML body", "{{ .RedirectTo }}", 4, 9],
] as const)("replaces only the selected %s text with %s at [%s, %s]", async (label, variable, start, end) => {
  const user = userEvent.setup();
  render(<MemoryRouter><EmailTemplateEditorPage context={context} templateKey="confirm-signup" /></MemoryRouter>);
  const field = screen.getByLabelText<HTMLInputElement | HTMLTextAreaElement>(label);
  const before = field.value;
  const other = screen.getByLabelText<HTMLInputElement | HTMLTextAreaElement>(label === "Subject" ? "HTML body" : "Subject");
  const otherBefore = other.value;
  field.focus();
  field.setSelectionRange(start, end);
  await user.click(screen.getByRole("button", { name: variable }));
  expect(field).toHaveValue(before.slice(0, start) + variable + before.slice(end));
  expect(field.selectionStart).toBe(start + variable.length);
  expect(other).toHaveValue(otherBefore);
});

it.each(emailNotifications)(
  "changes only the selected notification %s when saving a toggle and reset",
  async (key, field) => {
    vi.stubGlobal("PointerEvent", MouseEvent);
    const requestSave = vi.fn();
    const mailer = structuredClone(defaults);
    mailer.notifications[field].template = { subject: "Customized", body: "<p>customized</p>" };
    const snapshot = structuredClone(mailer);
    const user = userEvent.setup();
    render(<MemoryRouter><EmailTemplateEditorPage context={{
      ...context, auth: { ...context.auth, mailer }, requestSave,
    }} templateKey={key} /></MemoryRouter>);
    await user.click(screen.getByRole("switch", { name: "Enable notification" }));
    await user.click(screen.getByRole("button", { name: "Reset template" }));
    expect(screen.getByRole("switch", { name: "Enable notification" })).toBeChecked();
    expect(screen.getByLabelText("Subject")).toHaveValue(defaults.notifications[field].template.subject);
    expect(requestSave).not.toHaveBeenCalled();
    await user.click(screen.getAllByRole("button", { name: "Save changes" }).at(-1)!);
    await waitFor(() => expect(requestSave).toHaveBeenCalledTimes(1));
    const expected = structuredClone(snapshot);
    expected.notifications[field] = { enabled: true, template: defaults.notifications[field].template };
    expect(requestSave.mock.calls[0][0].value.mailer).toEqual(expected);
    expect(requestSave.mock.calls[0][0].dirty.mailer.notifications).toEqual({
      [field]: { enabled: true, template: { subject: true, body: true } },
    });
    expect(mailer).toEqual(snapshot);
  },
);
