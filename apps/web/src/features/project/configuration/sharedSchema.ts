import { z } from "zod";

export const updateSecretSchema = z.discriminatedUnion("action", [
  z.object({ action: z.literal(""), value: z.never().optional() }),
  z.object({ action: z.literal("retain"), value: z.never().optional() }),
  z.object({ action: z.literal("remove"), value: z.never().optional() }),
  z.object({
    action: z.literal("replace"),
    value: z.string().trim().min(1, "A replacement value is required"),
  }),
]);

export const emailAuthSchema = z.object({
  enabled: z.boolean(),
  allowSignup: z.boolean(),
  confirmEmail: z.boolean(),
  secureEmailChange: z.boolean(),
  doubleConfirmChanges: z.boolean(),
  securePasswordChange: z.boolean().optional().default(false),
  requireCurrentPassword: z.boolean().optional().default(false),
  preventLeakedPasswords: z.boolean().optional().default(false),
  minimumPasswordLength: z.number().int().min(6).max(72).optional().default(6),
  passwordRequirements: z.string().optional().default(''),
  emailOtpExpiration: z.number().int().min(60).max(86400).optional().default(3600),
  emailOtpLength: z.number().int().min(6).max(10).optional().default(8),
});

export const rateLimitSchema = z.object({
  emailSent: z.number().int().min(1).max(1_000_000),
  smsSent: z.number().int().min(1).max(1_000_000),
  tokenRefresh: z.number().int().min(1).max(1_000_000),
  tokenVerification: z.number().int().min(1).max(1_000_000),
  anonymousUsers: z.number().int().min(1).max(1_000_000),
  signupsAndSignins: z.number().int().min(1).max(1_000_000),
});
export const mfaSchema = z.object({
  totpEnrollEnabled: z.boolean(),
  totpVerifyEnabled: z.boolean(),
  phoneEnrollEnabled: z.boolean(),
  phoneVerifyEnabled: z.boolean(),
  maxEnrolledFactors: z.number().int().min(1).max(100),
  phoneOtpLength: z.number().int().min(4).max(10),
});
const allowedTemplateVariables = [
  ".ConfirmationURL",
  ".Token",
  ".TokenHash",
  ".SiteURL",
  ".Email",
  ".Data",
  ".RedirectTo",
] as const;
export const mailerTemplateSchema = z
  .object({
    subject: z
      .string()
      .max(255)
      .refine(
        (value) => !/[\r\n]/.test(value),
        "Subject must not contain a newline",
      ),
    body: z
      .string()
      .min(1, "Template body is required")
      .max(256 * 1024, "Template body must be at most 256 KiB"),
  })
  .superRefine((value, context) => {
    for (const [field, source] of Object.entries({
      subject: value.subject,
      body: value.body,
    })) {
      const matches = [...source.matchAll(/{{\s*([^{}]+?)\s*}}/g)];
      if (
        source.split("{{").length - 1 !== matches.length ||
        source.split("}}").length - 1 !== matches.length
      )
        context.addIssue({
          code: "custom",
          path: [field],
          message: "Invalid Go template action",
        });
      for (const match of matches)
        if (
          !(allowedTemplateVariables as readonly string[]).includes(
            match[1].trim(),
          )
        )
          context.addIssue({
            code: "custom",
            path: [field],
            message: "Unsupported template variable",
          });
    }
  });
export const mailerSchema = z.object({
  templates: z.object({
    confirmation: mailerTemplateSchema,
    invite: mailerTemplateSchema,
    magicLink: mailerTemplateSchema,
    emailChange: mailerTemplateSchema,
    recovery: mailerTemplateSchema,
    reauthentication: mailerTemplateSchema,
  }),
  notifications: z.object({
    passwordChanged: z.object({
      enabled: z.boolean(),
      template: mailerTemplateSchema,
    }),
    emailChanged: z.object({
      enabled: z.boolean(),
      template: mailerTemplateSchema,
    }),
    phoneChanged: z.object({
      enabled: z.boolean(),
      template: mailerTemplateSchema,
    }),
    identityLinked: z.object({
      enabled: z.boolean(),
      template: mailerTemplateSchema,
    }),
    identityUnlinked: z.object({
      enabled: z.boolean(),
      template: mailerTemplateSchema,
    }),
    mfaFactorEnrolled: z.object({
      enabled: z.boolean(),
      template: mailerTemplateSchema,
    }),
    mfaFactorUnenrolled: z.object({
      enabled: z.boolean(),
      template: mailerTemplateSchema,
    }),
  }),
});
