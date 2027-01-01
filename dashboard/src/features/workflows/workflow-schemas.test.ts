import { expect, it, vi } from "vitest"
import { createWorkflowSchema, updateWorkflowSchema, updateWorkflowSchemaFor } from "./workflow-schemas"

const base = { name: " My workflow ", cronExpression: "*/5 * * * *", timezone: "America/New_York" }
const heartbeat = { endpoint: "https://example.com", expectedStatusCode: "200" }

it("preserves create-only defaults and update payload optionality", () => {
    expect(createWorkflowSchema.parse({ ...base, kind: "HEARTBEAT", retainLogs: true, heartbeatPayload: { endpoint: heartbeat.endpoint } })).toEqual({
        name: "My workflow", cronExpression: "*/5 * * * *", timezone: "America/New_York", maxConsecutiveJobFailuresAllowed: 3, kind: "HEARTBEAT", retainLogs: false,
        heartbeatPayload: { endpoint: heartbeat.endpoint, expectedStatusCode: 200, headers: [], timeout: "" },
    })
    expect(createWorkflowSchema.parse({ ...base, kind: "CONTAINER", containerPayload: { image: " alpine " } })).toMatchObject({
        retainLogs: true, containerPayload: { image: "alpine", cmd: [], env: [], timeout: "" },
    })
    expect(updateWorkflowSchema.parse(base)).toEqual({ name: "My workflow", cronExpression: "*/5 * * * *", timezone: "America/New_York", maxConsecutiveJobFailuresAllowed: 3 })
    expect(updateWorkflowSchema.safeParse({ ...base, heartbeatPayload: { endpoint: heartbeat.endpoint } }).success).toBe(false)
    expect(createWorkflowSchema.safeParse({ ...base, kind: "HEARTBEAT" }).success).toBe(false)
    expect(createWorkflowSchema.safeParse({ ...base, kind: "OTHER" }).success).toBe(false)
})

it.each([createWorkflowSchema, updateWorkflowSchema])("requires a cron expression before submitting %#", schema => {
    const input = { ...base, kind: "HEARTBEAT", heartbeatPayload: heartbeat }
    for (const cronExpression of ["", "   "]) {
        const result = schema.safeParse({ ...input, cronExpression })
        expect(result.success).toBe(false)
        // One issue only: a missing expression is not also a malformed one.
        expect(result.error?.issues).toEqual([
            expect.objectContaining({ path: ["cronExpression"], message: "Cron expression is required" }),
        ])
    }
})

it.each([createWorkflowSchema, updateWorkflowSchema])("defaults an empty or omitted timezone to UTC %#", schema => {
    const input = { ...base, kind: "HEARTBEAT", heartbeatPayload: heartbeat }
    expect(schema.parse({ ...input, timezone: "" }).timezone).toBe("UTC")
    expect(schema.parse({ ...input, timezone: undefined }).timezone).toBe("UTC")
    expect(schema.parse({ ...input, timezone: " Europe/London " }).timezone).toBe("Europe/London")
    // Any-case timezones are accepted and canonicalized before submit.
    expect(schema.parse({ ...input, timezone: "america/new_york" }).timezone).toBe("America/New_York")
    expect(schema.parse({ ...input, timezone: "utc" }).timezone).toBe("UTC")
    for (const timezone of ["Local", "Factory", "localtime", "Not/AZone", "+05:30"]) {
        const result = schema.safeParse({ ...input, timezone })
        expect(result.success).toBe(false)
        expect(result.error?.issues).toEqual([
            expect.objectContaining({ path: ["timezone"], message: expect.stringMatching(/valid IANA timezone/) }),
        ])
    }
})

it.each([createWorkflowSchema, updateWorkflowSchema])("accepts a schedule that never occurs in its timezone per preview data %#", schema => {
    const input = { ...base, kind: "HEARTBEAT", heartbeatPayload: heartbeat }
    // 02:30 on October 1 when it is a Sunday always falls in the
    // Australia/Sydney spring-forward gap, so the server rejects this
    // combination even though the expression occurs in UTC. The schema
    // must not: that judgement rests on timezone data, and the
    // preview's embedded data differing from the server's would
    // otherwise block a schedule the server accepts. The preview
    // warns and the server decides on save.
    for (const timezone of ["Australia/Sydney", "australia/sydney"]) {
        const result = schema.safeParse({ ...input, cronExpression: "30 2 */100 10 */7", timezone })
        expect(result.success).toBe(true)
        expect(result.data?.timezone).toBe("Australia/Sydney")
    }
    // The same expression in UTC, and an ordinary Sydney schedule, pass.
    expect(schema.safeParse({ ...input, cronExpression: "30 2 */100 10 */7", timezone: "UTC" }).success).toBe(true)
    expect(schema.safeParse({ ...input, cronExpression: "30 2 * * *", timezone: "Australia/Sydney" }).success).toBe(true)
    // A calendar-impossible date still blocks, as one issue on the cron
    // expression naming the canonicalized zone: it never runs anywhere,
    // whatever the timezone data says. The OR day rule rescues April 31
    // when a restricted weekday also matches.
    for (const cronExpression of ["0 0 30 2 *", "0 0 31 4 *", "0 0 31 4 */7"]) {
        const impossible = schema.safeParse({ ...input, cronExpression, timezone: "America/New_York" })
        expect(impossible.success).toBe(false)
        expect(impossible.error?.issues).toEqual([
            expect.objectContaining({ path: ["cronExpression"], message: expect.stringMatching(/never runs in America\/New_York/) }),
        ])
    }
    expect(schema.safeParse({ ...input, cronExpression: "0 0 31 4 1", timezone: "America/New_York" }).success).toBe(true)
    // With an invalid timezone the timezone field reports alone; the
    // calendar check does not pile on a never-runs claim.
    const badZone = schema.safeParse({ ...input, cronExpression: "0 0 30 2 *", timezone: "Not/AZone" })
    expect(badZone.error?.issues).toEqual([
        expect.objectContaining({ path: ["timezone"], message: expect.stringMatching(/valid IANA timezone/) }),
    ])
})

it("accepts a timezone-dependent never-occurring schedule for container creation too", () => {
    const result = createWorkflowSchema.safeParse({
        ...base, kind: "CONTAINER", containerPayload: { image: "alpine" },
        cronExpression: "30 2 */100 10 */7", timezone: "Australia/Sydney",
    })
    expect(result.success).toBe(true)
    // A calendar-impossible date still blocks container creation.
    const impossible = createWorkflowSchema.safeParse({
        ...base, kind: "CONTAINER", containerPayload: { image: "alpine" },
        cronExpression: "0 0 31 4 *", timezone: "Australia/Sydney",
    })
    expect(impossible.success).toBe(false)
    expect(impossible.error?.issues).toEqual([
        expect.objectContaining({ path: ["cronExpression"], message: expect.stringMatching(/never runs in Australia\/Sydney/) }),
    ])
})

it.each([createWorkflowSchema, updateWorkflowSchema])("preserves shared validation and normalization %#", (schema) => {
    const input = { ...base, kind: "HEARTBEAT", heartbeatPayload: heartbeat }
    for (const cronExpression of ["* * * * *", "0 9 * * MON-FRI", "@daily", " 0  0 * * * ", "0 0 * * 7", "\uFEFF@daily", "\u00A00 9 * * *"]) {
        expect(schema.parse({ ...input, cronExpression }).cronExpression)
            .toBe(cronExpression.trim().split(/\s+/).join(" "))
    }
    for (const cronExpression of ["@every 5m", "TZ=UTC 0 0 * * *", "0 0 0 * * *", "60 * * * *", "0 0 * * 8", "5m", "*/10001 * * * *", "0 0 30 2 *", "0 0 31 4 *"]) {
        expect(schema.safeParse({ ...input, cronExpression }).success).toBe(false)
    }
    for (const name of [" a ", "a".repeat(51)]) {
        expect(schema.safeParse({ ...input, name }).success).toBe(false)
    }
    for (const maxConsecutiveJobFailuresAllowed of [2, 101, 3.5]) {
        expect(schema.safeParse({ ...input, maxConsecutiveJobFailuresAllowed }).success).toBe(false)
    }
    for (const expectedStatusCode of [100, 599]) {
        expect(schema.safeParse({ ...input, heartbeatPayload: { ...heartbeat, expectedStatusCode } }).success).toBe(true)
    }
    for (const expectedStatusCode of [99, 600, 200.5]) {
        expect(schema.safeParse({ ...input, heartbeatPayload: { ...heartbeat, expectedStatusCode } }).success).toBe(false)
    }
    for (const payload of [{ ...heartbeat, endpoint: "invalid" }, { ...heartbeat, headers: [{ key: " ", value: "" }] }]) {
        expect(schema.safeParse({ ...input, heartbeatPayload: payload }).success).toBe(false)
    }
    for (const [kind, field, payload, limit] of [
        ["HEARTBEAT", "heartbeatPayload", heartbeat, 300],
        ["CONTAINER", "containerPayload", { image: "alpine" }, 3600],
    ] as const) {
        for (const timeout of ["", `${limit}s`]) {
            expect(schema.safeParse({ ...base, kind, [field]: { ...payload, timeout } }).success).toBe(true)
        }
        for (const timeout of ["0s", `${limit + 1}s`, "invalid"]) {
            expect(schema.safeParse({ ...base, kind, [field]: { ...payload, timeout } }).success).toBe(false)
        }
    }
    expect(schema.parse({ ...base, kind: "CONTAINER", containerPayload: { image: " alpine ", cmd: [" echo ", " "], env: [" A=1 ", ""] } })).toMatchObject({
        containerPayload: { image: "alpine", cmd: ["echo"], env: ["A=1"], timeout: "" },
    })
    expect(schema.safeParse({ ...base, kind: "CONTAINER", containerPayload: { image: " " } }).success).toBe(false)
})

it.each([createWorkflowSchema, updateWorkflowSchema])(
    "accepts a catalog timezone the browser Intl data cannot resolve %#",
    schema => {
        // America/Coyhaique (tzdata 2025b) is unknown to older browsers:
        // Intl throws for it, but the server accepts it, so neither
        // schema may block on the browser's data. A name-only edit of a
        // workflow stored in this zone must save unchanged.
        const original = Intl.DateTimeFormat
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = function (
            locales?: string | string[],
            options?: Intl.DateTimeFormatOptions,
        ) {
            if (options?.timeZone === "America/Coyhaique") {
                throw new RangeError("Invalid time zone specified: America/Coyhaique")
            }
            return new original(locales, options)
        }
        vi.resetModules()
        try {
            const input = { ...base, kind: "HEARTBEAT", heartbeatPayload: heartbeat, cronExpression: "0 0 * * *" }
            for (const timezone of ["America/Coyhaique", "america/coyhaique"]) {
                const result = schema.safeParse({ ...input, timezone })
                expect(result.success, timezone).toBe(true)
                expect(result.data?.timezone).toBe("America/Coyhaique")
            }
            // Unknown names still block client-side.
            expect(schema.safeParse({ ...input, timezone: "America/New_Zone" }).success).toBe(false)
        } finally {
            ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
            vi.resetModules()
        }
    },
)

it("retains a stored zone newer than the catalog through update validation only", () => {
    // Server tzdata can move past the dashboard catalog: a workflow
    // stored in such a zone stays visible and passes form validation,
    // while unknown names that were never stored still reject. The
    // server rejects saving with it until wallcron and the catalog
    // catch up.
    const input = { ...base, cronExpression: "0 0 * * *", timezone: "America/New_Zone" }
    const retained = updateWorkflowSchemaFor("America/New_Zone")
    expect(retained.safeParse(input).success).toBe(true)
    expect(retained.parse(input).timezone).toBe("America/New_Zone")
    // A case variant folds back to the exact stored spelling.
    expect(retained.parse({ ...input, timezone: "america/new_zone" }).timezone).toBe("America/New_Zone")
    expect(retained.safeParse({ ...input, timezone: "America/Other_Zone" }).success).toBe(false)
    expect(updateWorkflowSchema.safeParse(input).success).toBe(false)
    expect(createWorkflowSchema.safeParse(
        { ...input, kind: "HEARTBEAT", heartbeatPayload: heartbeat },
    ).success).toBe(false)
})
