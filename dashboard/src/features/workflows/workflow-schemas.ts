import { z } from "zod"
import { type Duration, parseDuration } from "@alwatr/parse-duration"
import {
    canonicalizeTimezone,
    validateCronExpression,
    validateCronExpressionSyntax,
    validateTimezone,
} from "./cron-schedule"

const baseWorkflowSchema = z.object({
    name: z.string().trim().min(3, "Name must be at least 3 characters").max(50, "Name must be at most 50 characters"),
    // Syntax only at field level: occurrence depends on the timezone, so
    // it is checked combined with the canonicalized zone below.
    cronExpression: z.string()
        .transform(val => val.trim().split(/\s+/).filter(Boolean).join(" "))
        .superRefine((val, ctx) => {
            const error = validateCronExpressionSyntax(val)
            if (error) ctx.addIssue({ code: "custom", message: error })
        }),
    // Empty means UTC on the server; send it explicitly so the stored
    // schedule never depends on that default. Any-case input the form
    // accepted (america/new_york, utc) is canonicalized before submit.
    timezone: z.string().trim().default("UTC")
        .transform(val => canonicalizeTimezone(val))
        .superRefine((val, ctx) => {
            const error = validateTimezone(val)
            if (error) ctx.addIssue({ code: "custom", message: error })
        }),
    maxConsecutiveJobFailuresAllowed: z.coerce.number().int().min(3).max(100).default(3)
})

/**
 * Adds the combined expression+timezone occurrence check the server
 * performs: a schedule can parse and occur in UTC yet never occur in its
 * own timezone (every occurrence inside a spring-forward gap), and the
 * server rejects it. Runs on the parsed values, so the timezone is
 * already canonicalized. Syntax and timezone errors are reported by
 * their fields, so this only adds the occurrence issue, once, on the
 * cron expression. Applied to the final create/update schemas rather
 * than the base object, whose pick/extend the step schemas rely on
 * (pick rejects refined objects).
 */
function withScheduleOccurrenceCheck<T extends z.ZodType<{ cronExpression: string, timezone: string }>>(schema: T) {
    return schema.superRefine((data, ctx) => {
        if (validateTimezone(data.timezone) || validateCronExpressionSyntax(data.cronExpression)) return
        const error = validateCronExpression(data.cronExpression, data.timezone)
        if (error) ctx.addIssue({ code: "custom", path: ["cronExpression"], message: error })
    })
}

const heartbeatPayloadSchema = z.object({
    endpoint: z.url().trim().refine(val => val !== "", {
        message: "Please enter a valid URL"
    }),
    expectedStatusCode: z.coerce.number().int().min(100).max(599).refine(val => val >= 100 && val <= 599, {
        message: "Expected status code must be between 100 and 599"
    }),
    headers: z.array(
        z.object({
            key: z.string().trim().min(1, "Header key is required"),
            value: z.string().trim()
        })
    ).default([]),
    timeout: z.string().default("")
        .refine(val => {
            if (!val) return true
            try {
                const parsed = parseDuration(val as Duration, 's')
                return parsed > 0 && parsed <= 300
            } catch {
                return false
            }
        }, "Timeout must be a valid duration (e.g., '30s', '1m') max up to 5 minutes")
})

const containerPayloadSchema = z.object({
    image: z.string().trim().min(1, "Container image is required"),
    cmd: z.array(z.string().trim())
        .optional()
        .default([])
        .transform(val => val.filter(item => item !== "")),
    env: z.array(z.string().trim())
        .optional()
        .default([])
        .transform(val => val.filter(item => item !== "")),
    timeout: z.string().default("")
        .refine(val => {
            if (!val) return true
            try {
                const parsed = parseDuration(val as Duration, 's')
                return parsed > 0 && parsed <= 3600
            } catch {
                return false
            }
        }, "Timeout must be a valid duration (e.g., '30s', '5m') max up to 1 hour")
})

const baseCreateWorkflowSchema = baseWorkflowSchema.extend({
    retainLogs: z.boolean().default(true),
})

const heartbeatWorkflowFields = baseCreateWorkflowSchema.extend({
    kind: z.literal("HEARTBEAT"),
    heartbeatPayload: heartbeatPayloadSchema.extend({
        expectedStatusCode: heartbeatPayloadSchema.shape.expectedStatusCode.default(200),
    }),
})

const heartbeatWorkflowSchema = withScheduleOccurrenceCheck(heartbeatWorkflowFields).transform(data => ({
    ...data,
    retainLogs: false // HEARTBEAT workflows always have log_retention as false
}))

const containerWorkflowFields = baseCreateWorkflowSchema.extend({
    kind: z.literal("CONTAINER"),
    containerPayload: containerPayloadSchema,
})

const containerWorkflowSchema = withScheduleOccurrenceCheck(containerWorkflowFields)

export const createWorkflowSchema = z.discriminatedUnion("kind", [
    heartbeatWorkflowSchema,
    containerWorkflowSchema
])

export const createWorkflowStepSchemas = [
    baseCreateWorkflowSchema.pick({ name: true }).extend({ kind: z.enum(["HEARTBEAT", "CONTAINER"]) }),
    z.discriminatedUnion("kind", [
        heartbeatWorkflowFields.pick({ kind: true, heartbeatPayload: true }),
        containerWorkflowFields.pick({ kind: true, containerPayload: true }),
    ]),
    createWorkflowSchema,
]

export const updateWorkflowSchema = withScheduleOccurrenceCheck(baseWorkflowSchema.extend({
    maxConsecutiveJobFailuresAllowed: baseWorkflowSchema.shape.maxConsecutiveJobFailuresAllowed.refine(val => val >= 3, {
        message: "Maximum consecutive job failures allowed must be at least 3"
    }),
    heartbeatPayload: heartbeatPayloadSchema.optional(),
    containerPayload: containerPayloadSchema.optional(),
}))
