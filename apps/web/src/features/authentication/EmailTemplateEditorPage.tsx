import { zodResolver } from "@hookform/resolvers/zod";
import { BookOpen, ChevronRight } from "lucide-react";
import { useRef, useState } from "react";
import { z } from "zod";
import { useForm, type Resolver } from "react-hook-form";
import { Link, useParams } from "react-router-dom";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Toggle,
  useResetOnServerRevision,
} from "../project/configuration/fields";
import { mailerTemplateSchema } from "../project/configuration/sharedSchema";
import { defaultMailerConfiguration } from "../projects/projectSchema";
import {
  useAuthenticationWorkspace,
  type AuthenticationWorkspaceContext,
} from "./AuthenticationWorkspace";
import { emailNotifications, emailTemplates } from "./EmailsPage";
import { resolveMailer } from "./mailer";
import type { EmailTemplateConfig, MailerConfig } from "../../api/types";

type TemplateKey =
  (typeof emailTemplates)[number][0] | (typeof emailNotifications)[number][0];
type Info = {
  title: string;
  description: string;
  notification?: keyof MailerConfig["notifications"];
  template?: keyof MailerConfig["templates"];
};
function templateInfo(key: string): Info | undefined {
  const t = emailTemplates.find(([slug]) => slug === key);
  if (t) return { title: t[2], description: t[3], template: t[1] };
  const n = emailNotifications.find(([slug]) => slug === key);
  return n ? { title: n[2], description: n[3], notification: n[1] } : undefined;
}

export function EmailTemplateEditorPage({
  context: provided,
  templateKey: keyProp,
}: {
  context?: AuthenticationWorkspaceContext;
  templateKey?: TemplateKey;
}) {
  const workspace = useAuthenticationWorkspace();
  const context = provided ?? workspace;
  const { templateKey: routeKey } = useParams();
  const key = keyProp ?? routeKey ?? "";
  const info = templateInfo(key);
  if (!info)
    return (
      <main className="page">
        <h1>Template not found</h1>
        <Link to={`/projects/${context.projectId}/authentication/emails`}>
          Back to Emails
        </Link>
      </main>
    );
  const defaults = defaultMailerConfiguration();
  const mailer = resolveMailer(context.auth.mailer);
  const initial = info.template
    ? mailer.templates[info.template]
    : mailer.notifications[info.notification!].template;
  const fallback = info.template
    ? defaults.templates[info.template]
    : defaults.notifications[info.notification!].template;
  return (
    <TemplateEditor
      key={JSON.stringify([context.projectId, key])}
      context={context}
      serverMailer={mailer}
      info={info}
      initial={initial}
      fallback={fallback}
    />
  );
}

const editorSchema = mailerTemplateSchema.safeExtend({ enabled: z.boolean().optional() });

function TemplateEditor({
  context,
  serverMailer,
  info,
  initial,
  fallback,
}: {
  context: AuthenticationWorkspaceContext;
  serverMailer: MailerConfig;
  info: Info;
  initial: EmailTemplateConfig;
  fallback: EmailTemplateConfig;
}) {
  const enabled = info.notification
    ? serverMailer.notifications[info.notification].enabled
    : undefined;
  const form = useForm<EmailTemplateConfig & { enabled?: boolean }>({
    resolver: zodResolver(editorSchema) as Resolver<
      EmailTemplateConfig & { enabled?: boolean }
    >,
    defaultValues: { ...initial, ...(info.notification ? { enabled } : {}) },
  });
  useResetOnServerRevision(
    form as never,
    { ...initial, ...(info.notification ? { enabled } : {}) },
    context.revision,
  );
  const [mode, setMode] = useState<"source" | "preview">("source");
  const body = form.watch("body") ?? "";
  const sourceForm = useRef<HTMLFormElement>(null);
  const focusedField = useRef<"subject" | "body">("body");
  const insertVariable = (variable: string) => {
    const field = focusedField.current;
    const value = form.getValues(field);
    const editor = sourceForm.current?.elements.namedItem(field);
    const input = editor instanceof HTMLInputElement || editor instanceof HTMLTextAreaElement
      ? editor : undefined;
    const start = input?.selectionStart ?? value.length;
    const end = input?.selectionEnd ?? start;
    form.setValue(field, value.slice(0, start) + variable + value.slice(end), {
      shouldDirty: true,
      shouldValidate: true,
    });
    input?.setSelectionRange(start + variable.length, start + variable.length);
  };
  const submit = (value: EmailTemplateConfig & { enabled?: boolean }) => {
    const mailer = structuredClone(serverMailer);
    const template = { subject: value.subject, body: value.body };
    if (info.template) mailer.templates[info.template] = template;
    else {
      mailer.notifications[info.notification!].template = template;
      mailer.notifications[info.notification!].enabled = Boolean(value.enabled);
    }
    context.requestSave({
      section: "auth",
      value: { ...context.auth, mailer },
      dirty: {
        mailer: info.template
          ? { templates: { [info.template]: form.formState.dirtyFields } }
          : {
              notifications: {
                [info.notification!]: {
                  enabled: form.formState.dirtyFields.enabled,
                  template: {
                    subject: form.formState.dirtyFields.subject,
                    body: form.formState.dirtyFields.body,
                  },
                },
              },
            },
      },
      setError: (name, message) =>
        form.setError(
          name.replace(
            /^mailer\.(templates|notifications)\.[^.]+\./,
            "",
          ) as never,
          { type: "server", message },
        ),
    });
  };
  const lines = Math.max(1, body.split("\n").length);
  return (
    <main className="page auth-page auth-template-editor">
      <nav
        aria-label="Breadcrumb"
        className="flex items-center gap-2 text-sm text-muted-foreground"
      >
        <Link to={`/projects/${context.projectId}/authentication/emails`}>
          Emails
        </Link>
        <ChevronRight className="size-4" />
        <span className="text-foreground">{info.title}</span>
      </nav>
      <header className="page-heading">
        <div>
          <h1>{info.title}</h1>
          <p className="muted">{info.description}</p>
        </div>
        <a
          className="auth-docs-link"
          href="https://supabase.com/docs/guides/auth/auth-email-templates"
          target="_blank"
          rel="noreferrer"
        >
          <BookOpen aria-hidden="true" />
          Docs
        </a>
      </header>
      {info.notification && (
        <section className="auth-template-section">
          <h2>Configuration</h2>
          <div className="auth-settings-card">
            <div className="auth-settings-row">
              <Toggle
                className="auth-setting-toggle"
                label="Enable notification"
                description="Send this email to users when triggered."
                checked={Boolean(form.watch("enabled"))}
                onChange={(value) =>
                  form.setValue("enabled", value, { shouldDirty: true })
                }
              />
            </div>
            <footer className="auth-template-footer">
              <Button
                type="submit"
                form="email-template-form"
                disabled={!form.formState.isDirty}
              >
                Save changes
              </Button>
            </footer>
          </div>
        </section>
      )}
      <section className="auth-template-section">
        <h2>{info.notification ? "Content" : "Template"}</h2>
        <form
          id="email-template-form"
          ref={sourceForm}
          className="auth-settings-card"
          onSubmit={form.handleSubmit(submit)}
        >
          <div className="border-b border-border p-7">
            <label className="grid gap-2 text-sm font-medium">
              Subject
              <Input aria-label="Subject" {...form.register("subject")} onFocus={() => { focusedField.current = "subject"; }} />
            </label>
            {form.formState.errors.subject && (
              <p className="mt-2 text-sm text-destructive">
                {form.formState.errors.subject.message}
              </p>
            )}
          </div>
          <div className="p-7">
            <div className="mb-4 flex items-center justify-between">
              <label htmlFor="html-body" className="text-sm font-medium">
                Body
              </label>
              <div className="auth-source-toggle">
                <Button
                  type="button"
                  size="sm"
                  variant={mode === "source" ? "secondary" : "ghost"}
                  onClick={() => setMode("source")}
                >
                  Source
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant={mode === "preview" ? "secondary" : "ghost"}
                  onClick={() => setMode("preview")}
                >
                  Preview
                </Button>
              </div>
            </div>
            {mode === "preview" ? (
              <iframe
                title="Email template preview"
                sandbox=""
                className="auth-template-preview"
                srcDoc={body}
              />
            ) : (
              <div className="auth-template-code">
                <ol aria-hidden="true">
                  {Array.from({ length: lines }, (_, index) => (
                    <li key={index}>{index + 1}</li>
                  ))}
                </ol>
                <textarea
                  id="html-body"
                  aria-label="HTML body"
                  spellCheck={false}
                  {...form.register("body")}
                  onFocus={() => { focusedField.current = "body"; }}
                />
              </div>
            )}
            {form.formState.errors.body && (
              <p className="mt-2 text-sm text-destructive">
                {form.formState.errors.body.message}
              </p>
            )}
            <div className="mt-6">
              <p className="text-sm font-medium">Template variables</p>
              <p className="mt-1 text-sm text-muted-foreground">
                Data placeholders that can be inserted into the subject or body.
              </p>
              <div className="auth-template-variables">
                {[
                  "{{ .ConfirmationURL }}",
                  "{{ .Token }}",
                  "{{ .TokenHash }}",
                  "{{ .SiteURL }}",
                  "{{ .Email }}",
                  "{{ .Data }}",
                  "{{ .RedirectTo }}",
                ].map((variable) => (
                  <button
                    type="button"
                    key={variable}
                    onClick={() => insertVariable(variable)}
                  >
                    {variable}
                  </button>
                ))}
              </div>
            </div>
          </div>
          <div className="flex justify-between border-t border-border p-5">
            <Button
              type="button"
              variant="outline"
              onClick={() => {
                setMode("source");
                form.reset(
                  { ...fallback, ...(info.notification ? { enabled: form.getValues("enabled") } : {}) },
                  { keepDefaultValues: true },
                );
              }}
            >
              Reset template
            </Button>
            <Button type="submit" disabled={!form.formState.isDirty}>
              Save changes
            </Button>
          </div>
        </form>
      </section>
    </main>
  );
}
