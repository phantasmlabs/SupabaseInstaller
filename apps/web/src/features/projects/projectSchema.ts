import { projectSlugPattern } from "./projectSlug";
import { emailAuthSchema, mailerSchema, mfaSchema, rateLimitSchema } from "../project/configuration/sharedSchema";
import { z } from "zod";
import { capacityIssues, capacitySchema } from "../project/configuration/capacity";
import { bytesPerMiB, maxUploadLimitMiB } from "../project/configuration/uploadLimit";
import type {
  CreateProjectConfiguration,
  ProjectConfiguration,
  Preset,
  Services,
} from "../../api/types";

export const PRESETS = ["LIGHTWEIGHT", "STANDARD", "FULL", "CUSTOM"] as const;
export const SUPABASE_VERSION = "self-hosted/latest";
export const OAUTH_PROVIDERS = [
  "apple",
  "azure",
  "bitbucket",
  "discord",
  "facebook",
  "figma",
  "github",
  "gitlab",
  "google",
  "kakao",
  "keycloak",
  "linkedin_oidc",
  "notion",
  "slack_oidc",
  "snapchat",
  "spotify",
  "twitch",
  "twitter",
  "workos",
  "x",
  "zoom",
] as const;
export type OAuthProvider = (typeof OAUTH_PROVIDERS)[number];
export type PresetName = (typeof PRESETS)[number];
export const specialFields: Record<string, string> = {
  azure: "tenantUrl",
  github: "enterpriseUrl",
  gitlab: "selfHostedUrl",
  keycloak: "realmUrl",
};
export const lightweightServices: Services = {
  database: true,
  gateway: true,
  auth: true,
  rest: true,
  studio: true,
  postgresMeta: true,
  realtime: false,
  storage: false,
  imgproxy: false,
  functions: false,
  supavisor: false,
  logs: false,
  vector: false,
  directDb: false,
};

const url = (message = "Enter an http or https URL") =>
  z.string().refine((value) => {
    try {
      const parsed = new URL(value);
      return (
        !/[\s\u0000-\u001f]/.test(value) &&
        (parsed.protocol === "http:" || parsed.protocol === "https:") &&
        !!parsed.hostname
      );
    } catch {
      return false;
    }
  }, message);
export function validateOAuthFields(
  provider: string,
  { enabled, fields }: { enabled: boolean; fields: Record<string, string> },
  context: z.RefinementCtx,
  path: string[] = [],
) {
  const field = specialFields[provider];
  for (const key of Object.keys(fields)) {
    if (key !== field && key !== "skipNonceChecks" && key !== "allowUsersWithoutEmail")
      context.addIssue({
        code: "custom",
        path: [...path, "fields", key],
        message: "Unsupported provider field",
      });
  }
  if (!field) return;
  const value = fields[field]?.trim();
  const required = provider === "azure" || provider === "keycloak";
  if (enabled && required && !value)
    context.addIssue({
      code: "custom",
      path: [...path, "fields", field],
      message: "Required for this provider",
    });
  if (value && (!/^https?:\/\//i.test(value) || !url().safeParse(value).success))
    context.addIssue({
      code: "custom",
      path: [...path, "fields", field],
      message: "Enter an http or https URL",
    });
}

const sharedBuffers = z.string().refine((value) => value === '' || /^[1-9][0-9]*(?:B|kB|MB|GB|TB|KiB|MiB|GiB|TiB)$/.test(value), 'Shared buffers must be a positive integer followed by a supported memory unit');
export const validDomain = (value: string) => {
  if (!value || /[\/ ]/.test(value) || value.includes("://")) return false;
  let host = value;
  if (host.startsWith("[")) {
    const end = host.indexOf("]");
    if (end < 0 || !/^:\d+$/.test(host.slice(end + 1))) return false;
    host = host.slice(1, end);
  }
  const colonCount = (host.match(/:/g) || []).length;
  if (colonCount === 1 && /:[0-9]+$/.test(host))
    host = host.slice(0, host.lastIndexOf(":"));
  const ipv4 = /^(?:[0-9]{1,3}\.){3}[0-9]{1,3}$/.test(host)
    ? host.split(".")
    : undefined;
  if (
    host === "localhost" ||
    (ipv4 &&
      ipv4.every(
        (part) => part === String(Number(part)) && Number(part) <= 255,
      )) ||
    (host.includes(":") &&
      (() => {
        try {
          new URL(`http://[${host}]`);
          return true;
        } catch {
          return false;
        }
      })())
  )
    return true;
  if (host.length > 253 || !host.includes(".")) return false;
  return host
    .split(".")
    .every((label) => projectSlugPattern.test(label));
};

export const projectDomainFromBase = (slug: string, siteUrl: string) => {
  const base = siteUrl
    .trim()
    .replace(/^https?:\/\//i, "")
    .replace(/\/$/, "")
    .toLowerCase();
  return slug && base ? `${slug.toLowerCase()}.${base}` : "";
};
export const redactedSecretSchema = z.object({
  action: z.literal(""),
  value: z.never().optional(),
});
const secret = z.discriminatedUnion("action", [
  z.object({ action: z.literal(""), value: z.never().optional() }),
  z.object({
    action: z.literal("replace"),
    value: z.string().trim().min(1, "A replacement value is required"),
  }),
]);
const services = z
  .object({
    database: z.boolean(),
    gateway: z.boolean(),
    auth: z.boolean(),
    rest: z.boolean(),
    studio: z.boolean(),
    postgresMeta: z.boolean(),
    realtime: z.boolean(),
    storage: z.boolean(),
    imgproxy: z.boolean(),
    functions: z.boolean(),
    supavisor: z.boolean(),
    logs: z.boolean(),
    vector: z.boolean(),
    directDb: z.boolean(),
  })
  .superRefine((value, context) => {
    if (!value.database)
      context.addIssue({
        code: "custom",
        path: ["database"],
        message: "PostgreSQL is required",
      });
    if (value.studio && !value.postgresMeta)
      context.addIssue({
        code: "custom",
        path: ["postgresMeta"],
        message: "postgres-meta is required by Studio",
      });
    if (value.storage && !value.rest)
      context.addIssue({
        code: "custom",
        path: ["storage"],
        message: "Storage requires PostgREST",
      });
    if (value.imgproxy && !value.storage)
      context.addIssue({
        code: "custom",
        path: ["imgproxy"],
        message: "Image Transformation requires Storage",
      });
    if (value.vector !== value.logs)
      context.addIssue({
        code: "custom",
        path: ["vector"],
        message: "Logs and Vector must be enabled together",
      });
    if (
      (value.auth ||
        value.rest ||
        value.studio ||
        value.realtime ||
        value.storage ||
        value.functions) &&
      !value.gateway
    )
      context.addIssue({
        code: "custom",
        path: ["gateway"],
        message: "API Gateway is required by enabled services",
      });
  });
const smtp = z
  .object({
    enabled: z.boolean(),
    host: z.string(),
    port: z.number().int().min(0).max(65535),
    username: z.string(),
    passwordSet: z.boolean(),
    password: secret,
    senderEmail: z.string(),
    senderName: z.string(),
  })
  .superRefine((value, context) => {
    if (value.passwordSet && value.password.action !== "replace")
      context.addIssue({
        code: "custom",
        path: ["passwordSet"],
        message:
          "Secret presence is server-derived; use replace for a new value",
      });
    if (!value.enabled) return;
    if (value.port < 1)
      context.addIssue({
        code: "custom",
        path: ["port"],
        message: "Port must be between 1 and 65535 when SMTP is enabled",
      });
    for (const field of ["host", "username", "senderName"] as const)
      if (!value[field].trim())
        context.addIssue({
          code: "custom",
          path: [field],
          message: "Required when SMTP is enabled",
        });
    if (!z.email().safeParse(value.senderEmail).success)
      context.addIssue({
        code: "custom",
        path: ["senderEmail"],
        message: "Enter a valid email address",
      });
    if (!value.passwordSet && value.password.action !== "replace")
      context.addIssue({
        code: "custom",
        path: ["password"],
        message: "Enter an SMTP password",
      });
  });
const oauth = z
  .object({
    enabled: z.boolean(),
    clientId: z.string(),
    secretSet: z.boolean(),
    secret,
    fields: z.record(z.string(), z.string()),
  })
  .superRefine((value, context) => {
    if (value.secretSet && value.secret.action !== "replace")
      context.addIssue({
        code: "custom",
        path: ["secretSet"],
        message:
          "Secret presence is server-derived; use replace for a new value",
      });
    if (!value.enabled) return;
    if (!value.clientId.trim())
      context.addIssue({
        code: "custom",
        path: ["clientId"],
        message: "Required when provider is enabled",
      });
    if (!value.secretSet && value.secret.action !== "replace")
      context.addIssue({
        code: "custom",
        path: ["secret"],
        message: "Enter a client secret",
      });
  });
const phone = z
  .object({
    enabled: z.boolean(),
    provider: z.string(),
    secretSet: z.boolean(),
    secret,
    fields: z.record(z.string(), z.string()),
  })
  .superRefine((value, context) => {
    if (value.secretSet && value.secret.action !== "replace")
      context.addIssue({
        code: "custom",
        path: ["secretSet"],
        message:
          "Secret presence is server-derived; use replace for a new value",
      });
    if (
      !value.enabled &&
      !value.provider &&
      !Object.keys(value.fields).length &&
      !value.secretSet &&
      value.secret.action === ""
    )
      return;
    if (!["twilio", "messagebird", "textlocal"].includes(value.provider))
      context.addIssue({
        code: "custom",
        path: ["provider"],
        message: "Choose Twilio, MessageBird, or Textlocal",
      });
    const allowed =
      value.provider === "twilio"
        ? ["accountSid", "messageServiceSid", "verifySid"]
        : value.provider === "messagebird"
          ? ["originator"]
          : value.provider === "textlocal"
            ? ["sender"]
            : [];
    for (const field of Object.keys(value.fields))
      if (!allowed.includes(field))
        context.addIssue({
          code: "custom",
          path: ["fields", field],
          message: "Unsupported provider field",
        });
    if (value.enabled) {
      const required =
        value.provider === "twilio"
          ? ["accountSid", "messageServiceSid"]
          : value.provider === "messagebird"
            ? ["originator"]
            : value.provider === "textlocal"
              ? ["sender"]
              : [];
      for (const field of required)
        if (!value.fields[field]?.trim())
          context.addIssue({
            code: "custom",
            path: ["fields", field],
            message: "Required for this provider",
          });
      if (!value.secretSet && value.secret.action !== "replace")
        context.addIssue({
          code: "custom",
          path: ["secret"],
          message: "Enter a provider secret",
        });
    }
  });
const auth = z
  .object({
    enabled: z.boolean(),
    jwtExpiry: z.number().int().min(1).max(604800),
    disableSignup: z.boolean(),
    email: emailAuthSchema,
    phone,
    anonymousSignIn: z.boolean(),
    manualLinking: z.boolean().optional().default(false),
    redirectUrls: z.array(url()),
    oauth: z.record(z.string(), oauth),
    smtp,
    mailer: mailerSchema,
    rateLimits: rateLimitSchema,
    mfa: mfaSchema,
  })
  .superRefine((value, context) => {
    if (value.disableSignup !== !value.email.allowSignup)
      context.addIssue({
        code: "custom",
        path: ["disableSignup"],
        message: "Must match the email signup policy",
      });
    if (
      value.disableSignup &&
      (value.phone.enabled ||
        value.anonymousSignIn ||
        Object.values(value.oauth).some((item) => item.enabled))
    )
      context.addIssue({
        code: "custom",
        path: ["disableSignup"],
        message:
          "Phone, anonymous, and OAuth signup require signup to be enabled",
      });
    if (value.email.secureEmailChange !== value.email.doubleConfirmChanges)
      context.addIssue({
        code: "custom",
        path: ["email", "secureEmailChange"],
        message: "Must match double confirmation",
      });
    for (const [provider, item] of Object.entries(value.oauth)) {
      if (!(OAUTH_PROVIDERS as readonly string[]).includes(provider))
        context.addIssue({
          code: "custom",
          path: ["oauth", provider],
          message: "Unsupported OAuth provider",
        });
      validateOAuthFields(provider, item, context, ["oauth", provider]);
    }
  });
const storage = z
  .object({
    backend: z.enum(["local", "s3", "aws-s3", "r2"]),
    s3CompatibleApi: z.boolean(),
    bucket: z.string(),
    region: z.string(),
    endpoint: z.string(),
    accountId: z.string(),
    accessKeyId: z.string(),
    secretAccessKeySet: z.boolean(),
    secretAccessKey: secret,
    forcePathStyle: z.boolean(),
    uploadFileSizeLimit: z.number().int().min(bytesPerMiB).max(maxUploadLimitMiB * bytesPerMiB),
    localPath: z.string(),
  })
  .superRefine((value, context) => {
    if (value.secretAccessKeySet && value.secretAccessKey.action !== "replace")
      context.addIssue({
        code: "custom",
        path: ["secretAccessKeySet"],
        message:
          "Secret presence is server-derived; use replace for a new value",
      });
    if (
      ![
        "",
        "./volumes/storage",
        "volumes/storage",
        "/var/lib/storage",
      ].includes(value.localPath)
    )
      context.addIssue({
        code: "custom",
        path: ["localPath"],
        message: "Storage path must be managed by the runtime",
      });
    if (value.backend === "local") {
      if (
        value.bucket ||
        value.region ||
        value.endpoint ||
        value.accountId ||
        value.accessKeyId ||
        value.secretAccessKeySet ||
        value.secretAccessKey.action !== "" ||
        value.forcePathStyle
      )
        context.addIssue({
          code: "custom",
          path: ["backend"],
          message: "Local storage cannot include object-storage settings",
        });
      return;
    }
    for (const field of ["bucket", "accessKeyId"] as const)
      if (!value[field].trim())
        context.addIssue({
          code: "custom",
          path: [field],
          message: "Required for object storage",
        });
    if (value.backend !== "r2" && !value.region.trim())
      context.addIssue({
        code: "custom",
        path: ["region"],
        message: "Region is required",
      });
    if (!value.secretAccessKeySet && value.secretAccessKey.action !== "replace")
      context.addIssue({
        code: "custom",
        path: ["secretAccessKey"],
        message: "Enter a secret access key",
      });
    if (value.backend === "s3" && !value.endpoint.trim())
      context.addIssue({
        code: "custom",
        path: ["endpoint"],
        message: "Endpoint is required for generic S3",
      });
    if (value.backend === "r2" && !/^[a-f0-9]{32}$/.test(value.accountId))
      context.addIssue({
        code: "custom",
        path: ["accountId"],
        message: "Account ID must be exactly 32 lowercase hexadecimal characters",
      });
    if (value.backend === "r2" && !value.forcePathStyle)
      context.addIssue({ code: "custom", path: ["forcePathStyle"], message: "Cloudflare R2 requires path-style addressing" });
    if (value.backend === "r2" && value.endpoint)
      context.addIssue({
        code: "custom",
        path: ["endpoint"],
        message: "R2 endpoint is derived from account ID",
      });
    if (value.endpoint && !url().safeParse(value.endpoint).success)
      context.addIssue({
        code: "custom",
        path: ["endpoint"],
        message: "Enter an http or https URL",
      });
  });
const envName = /^[A-Z_][A-Z0-9_]*$/;
const reserved = new Set([
  "ANON_KEY",
  "SERVICE_ROLE_KEY",
  "JWT_SECRET",
  "SUPABASE_URL",
  "SUPABASE_PUBLIC_URL",
  "FUNCTIONS_VERIFY_JWT",
  "POSTGRES_PASSWORD",
]);
const functions = z
  .object({
    defaultJwtVerification: z.boolean(),
    workerTimeoutMs: z.number().int().min(1000).max(3600000).optional(),
    memoryLimitMb: z.number().int().min(16).max(4096).optional(),
    variables: z.array(
      z.object({ name: z.string(), valueSet: z.boolean(), value: secret }),
    ),
  })
  .superRefine((value, context) =>
    value.variables.forEach((item, index) => {
      if (
        !envName.test(item.name) ||
        reserved.has(item.name) ||
        item.name.startsWith("SUPABASE_")
      )
        context.addIssue({
          code: "custom",
          path: ["variables", index, "name"],
          message: "Reserved or invalid environment name",
        });
      if (item.valueSet && item.value.action !== "replace")
        context.addIssue({
          code: "custom",
          path: ["variables", index, "valueSet"],
          message:
            "Secret presence is server-derived; use replace for a new value",
        });
    }),
  );
const port = z.number().int().min(0).max(65535);
const baseConfiguration = z.object({
  revision: z.number().int().nonnegative(),
  general: z.object({
    domain: z.string(),
    siteUrl: z.string(),
    authSiteUrl: z.string().default(""),
    // New servers follow the official channel; accept an installed v0 release
    // so legacy projects can still be edited and upgraded through Actions.
    supabaseVersion: z.union([z.literal(SUPABASE_VERSION), z.string().regex(/^self-hosted\/v0\.\d+\.\d+$/)]),
    studioUsername: z.string().trim().min(1, "Studio username is required").default("supabase"),
    studioPasswordSet: z.boolean().default(false),
    studioPassword: secret.default({ action: "" }),
  }),
  services,
  auth,
  storage,
  realtime: z.object({
    maxConnections: z.number().int().min(1).max(100000),
    databasePoolSize: z.number().int().min(1).max(10000),
    logLevel: z.enum(["debug", "info", "warn", "error"]),
  }),
  functions,
  database: z.object({
    capacity: capacitySchema.optional(),
    version: z.string(),
    directPort: z.boolean(),
    directPortNumber: port,
    maxConnections: z.number().int().min(1).max(100000),
    sharedBuffers,
    extensions: z.array(z.string()),
  }),
  pooler: z.object({
    transactionPort: port,
    sessionPort: port,
    poolSize: z.number().int().min(1).max(100000),
    internalDbPoolSize: z.number().int().min(1).max(100000),
    maxClientConnections: z.number().int().min(1).max(100000),
  }),
  network: z.object({
    gateway: z.enum(["envoy", "kong"]),
    httpsMode: z.literal("external"),
    managedTls: z.object({ certificateName: z.string(), certificateFile: z.string(), privateKeyFile: z.string() }).optional(),
    internalGatewayPort: port.optional(),
    apiPort: port,
    studioPort: port,
    directDatabasePort: port,
    poolerPort: port,
  }),
});
export const projectConfigurationSchema = baseConfiguration.superRefine(
  (value, context) => {
    const ports: Array<[string, number]> = [
      ["apiPort", value.network.apiPort],
      ["studioPort", value.network.studioPort],
      ["directDatabasePort", value.network.directDatabasePort],
      ["transactionPort", value.pooler.transactionPort],
      ["sessionPort", value.pooler.sessionPort],
    ];
    const seen = new Map<number, string>();
    for (const [name, item] of ports)
      if (item && seen.has(item))
        context.addIssue({
          code: "custom",
          path: [
            "network",
            name === "transactionPort" || name === "sessionPort"
              ? "poolerPort"
              : name,
          ],
          message: `Port conflicts with ${seen.get(item)}`,
        });
      else if (item) seen.set(item, name);
    if (
      value.network.poolerPort &&
      value.network.poolerPort !== value.pooler.sessionPort &&
      seen.has(value.network.poolerPort)
    )
      context.addIssue({
        code: "custom",
        path: ["network", "poolerPort"],
        message: `Port conflicts with ${seen.get(value.network.poolerPort)}`,
      });
    else if (
      value.network.poolerPort &&
      value.network.poolerPort !== value.pooler.sessionPort
    )
      seen.set(value.network.poolerPort, "poolerPort");
    if (value.services.auth !== value.auth.enabled)
      context.addIssue({
        code: "custom",
        path: ["auth", "enabled"],
        message: "Auth service and Auth configuration must match",
      });
    if (
      value.services.storage &&
      (!value.services.database ||
        !value.services.rest ||
        !value.services.gateway)
    )
      context.addIssue({
        code: "custom",
        path: ["services", "storage"],
        message: "Storage requires database, REST and API Gateway",
      });
    if (value.services.functions && !value.services.gateway)
      context.addIssue({
        code: "custom",
        path: ["services", "functions"],
        message: "Functions requires API Gateway",
      });
    if (
      value.services.supavisor &&
      (value.pooler.transactionPort === 0) !== (value.pooler.sessionPort === 0)
    )
      context.addIssue({
        code: "custom",
        path: ["pooler", "sessionPort"],
        message:
          "Supavisor transaction and session ports must both be allocated or both be zero",
      });
    if (
      value.services.supavisor &&
      value.network.poolerPort &&
      value.network.poolerPort !== value.pooler.sessionPort
    )
      context.addIssue({
        code: "custom",
        path: ["network", "poolerPort"],
        message: "Pooler port must match the session port",
      });
    if (value.services.directDb !== value.database.directPort)
      context.addIssue({
        code: "custom",
        path: ["database", "directPort"],
        message: "Direct database service and database exposure must match",
      });
    if (
      !value.services.directDb &&
      (value.database.directPortNumber || value.network.directDatabasePort)
    )
      context.addIssue({
        code: "custom",
        path: ["network", "directDatabasePort"],
        message: "Direct database ports require the Direct DB service",
      });
    if (
      value.network.internalGatewayPort &&
      value.network.internalGatewayPort !== 8000
    )
      context.addIssue({
        code: "custom",
        path: ["network", "internalGatewayPort"],
        message: "Pinned gateway only supports port 8000",
      });
    if (value.database.capacity) {
      for (const message of capacityIssues(value.database.capacity, value.database.maxConnections, value)) {
        context.addIssue({ code: "custom", path: ["database", "capacity", "root"], message });
      }
    }
    if (value.database.version !== "17")
      context.addIssue({
        code: "custom",
        path: ["database", "version"],
        message: "The pinned runtime requires PostgreSQL 17",
      });
    if (value.database.extensions.length)
      context.addIssue({
        code: "custom",
        path: ["database", "extensions"],
        message: "Extensions are unsupported by the pinned renderer",
      });
  },
);
export type ProjectConfigurationForm = z.infer<
  typeof projectConfigurationSchema
>;
export interface ProjectForm {
  name: string;
  slug: string;
  preset: PresetName;
  deployment?: { mode: "standalone" };
  configuration: ProjectConfigurationForm;
}
export const projectSlugSchema = z
  .string()
  .regex(
    projectSlugPattern,
    "Use lowercase letters, numbers, and hyphens",
  );
export const projectSchema = z
  .object({
    name: z.string().trim().min(1, "Server name is required").max(80),
    slug: projectSlugSchema,
    preset: z.enum(PRESETS),
    deployment: z.strictObject({ mode: z.literal("standalone") }).optional(),
    configuration: projectConfigurationSchema,
  })
  .superRefine((value, context) => {
    if (!url().safeParse(value.configuration.general.siteUrl).success)
      context.addIssue({
        code: "custom",
        path: ["configuration", "general", "siteUrl"],
        message: "Enter an http or https URL",
      });
    if (value.configuration.general.authSiteUrl && !url().safeParse(value.configuration.general.authSiteUrl).success)
      context.addIssue({ code: "custom", path: ["configuration", "general", "authSiteUrl"], message: "Enter an http or https URL" });
  });
export function applyPreset(preset: Preset): Services {
  const value = { ...lightweightServices };
  if (preset === "STANDARD" || preset === "FULL")
    Object.assign(value, {
      realtime: true,
      storage: true,
      functions: true,
      supavisor: true,
    });
  if (preset === "FULL")
    Object.assign(value, { imgproxy: true, logs: true, vector: true });
  return value;
}
const emptySecret = (): { action: "" } => ({ action: "" });
export const defaultMailerConfiguration = () => {
  const template = (subject: string) => ({
    subject,
    body: `<!doctype html>\n<html>\n  <body>\n    <h2>${subject}</h2>\n  </body>\n</html>`,
  });
  const notification = (subject: string) => ({
    enabled: false,
    template: template(subject),
  });
  return {
    templates: {
      confirmation: template("Confirm your signup"),
      invite: template("You have been invited"),
      magicLink: template("Your magic link"),
      emailChange: template("Confirm email change"),
      recovery: template("Reset password"),
      reauthentication: template("Confirm reauthentication"),
    },
    notifications: {
      passwordChanged: notification("Your password was changed"),
      emailChanged: notification("Your email address was changed"),
      phoneChanged: notification("Your phone number was changed"),
      identityLinked: notification("A sign-in method was linked"),
      identityUnlinked: notification("A sign-in method was removed"),
      mfaFactorEnrolled: notification("An MFA method was added"),
      mfaFactorUnenrolled: notification("An MFA method was removed"),
    },
  };
};
export function defaultConfiguration(
  preset: PresetName = "LIGHTWEIGHT",
): ProjectConfiguration {
  const selected = applyPreset(preset);
  return {
    revision: 0,
    general: { domain: "", siteUrl: "", authSiteUrl: "", supabaseVersion: SUPABASE_VERSION, studioUsername: "supabase", studioPasswordSet: false, studioPassword: emptySecret() },
    services: selected,
    auth: {
      enabled: selected.auth,
      jwtExpiry: 3600,
      disableSignup: false,
      email: {
        enabled: true,
        allowSignup: true,
        confirmEmail: false,
        secureEmailChange: false,
        doubleConfirmChanges: false,
        securePasswordChange: false,
        requireCurrentPassword: false,
        preventLeakedPasswords: false,
        minimumPasswordLength: 6,
        passwordRequirements: '',
        emailOtpExpiration: 3600,
        emailOtpLength: 8,
      },
      phone: {
        enabled: false,
        provider: "",
        secretSet: false,
        secret: emptySecret(),
        fields: {},
      },
      anonymousSignIn: false,
      manualLinking: false,
      redirectUrls: [],
      oauth: {},
      smtp: {
        enabled: false,
        host: "",
        port: 587,
        username: "",
        passwordSet: false,
        password: emptySecret(),
        senderEmail: "",
        senderName: "",
      },
      mailer: defaultMailerConfiguration(),
      rateLimits: {
        emailSent: 30,
        smsSent: 30,
        tokenRefresh: 150,
        tokenVerification: 30,
        anonymousUsers: 30,
        signupsAndSignins: 30,
      },
      mfa: {
        totpEnrollEnabled: true,
        totpVerifyEnabled: true,
        phoneEnrollEnabled: false,
        phoneVerifyEnabled: false,
        maxEnrolledFactors: 10,
        phoneOtpLength: 6,
      },
    },
    storage: {
      backend: "local",
      s3CompatibleApi: false,
      bucket: "",
      region: "",
      endpoint: "",
      accountId: "",
      accessKeyId: "",
      secretAccessKeySet: false,
      secretAccessKey: emptySecret(),
      forcePathStyle: false,
      uploadFileSizeLimit: 50 * 1024 * 1024,
      localPath: "",
    },
    realtime: { maxConnections: 100, databasePoolSize: 5, logLevel: "info" },
    functions: {
      defaultJwtVerification: true,
      variables: [],
    },
    database: {
      version: "17",
      directPort: false,
      directPortNumber: 0,
      maxConnections: 100,
      sharedBuffers: "",
      extensions: [],
    },
    pooler: {
      transactionPort: 0,
      sessionPort: 0,
      poolSize: 20,
      internalDbPoolSize: 5,
      maxClientConnections: 100,
    },
    network: {
      gateway: "envoy",
      httpsMode: "external",
      internalGatewayPort: 0,
      apiPort: 0,
      studioPort: 0,
      directDatabasePort: 0,
      poolerPort: 0,
    },
  };
}
/** Strip update-only markers and values before a create request crosses the API boundary. */
export function normalizeCreateConfiguration(
  value: ProjectConfigurationForm,
): CreateProjectConfiguration {
  const walk = (input: unknown): unknown => {
    if (Array.isArray(input)) return input.map(walk);
    if (!input || typeof input !== "object") return input;
    const output: Record<string, unknown> = {};
    for (const [key, child] of Object.entries(input)) {
      if (key === "action" && (child === "retain" || child === "remove")) {
        output.action = "";
        continue;
      }
      if (
        key === "value" &&
        typeof (input as { action?: unknown }).action === "string" &&
        (input as { action: string }).action !== "replace"
      )
        continue;
      output[key] = walk(child);
    }
    return output;
  };
  return walk(value) as CreateProjectConfiguration;
}
export function slugify(value: string) {
  return value
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-/, "")
    .slice(0, 63)
    .replace(/-$/, "");
}
