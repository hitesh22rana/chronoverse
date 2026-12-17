import { expect, it, vi } from "vitest"
import {
    canonicalizeTimezone,
    describeCronExpression,
    isValidTimezone,
    nextCronRun,
    parseCronExpression,
    presetForCronExpression,
    timezoneOptions,
    validateCronExpression,
    validateTimezone,
} from "./cron-schedule"
import { formatNextWorkflowRun, formatWorkflowSchedule } from "./workflow-schedule"

it("accepts five-field expressions with lists, ranges, steps and names", () => {
    for (const expression of [
        "* * * * *",
        "*/15 * * * *",
        "0 9 * * MON-FRI",
        "30 2 1 jan *",
        "0,30 9-17/2 * * 1,3,5",
        "0 0 29 2 *",
        "2/3 * * * *",
        "*/10000 * * * *",
        "  0   0  *  *  *  ",
    ]) {
        expect(validateCronExpression(expression), expression).toBeNull()
        expect(parseCronExpression(expression), expression).not.toBeNull()
    }
    expect(parseCronExpression("0 9 * * MON-FRI")?.daysOfWeek).toEqual([1, 2, 3, 4, 5])
    expect(parseCronExpression("0 0 * JAN-MAR *")?.months).toEqual([1, 2, 3])
})

it("accepts the supported descriptors and expands them", () => {
    expect(parseCronExpression("@yearly")?.expression).toBe("0 0 1 1 *")
    expect(parseCronExpression("@annually")?.expression).toBe("0 0 1 1 *")
    expect(parseCronExpression("@monthly")?.expression).toBe("0 0 1 * *")
    expect(parseCronExpression("@weekly")?.expression).toBe("0 0 * * 0")
    expect(parseCronExpression("@daily")?.expression).toBe("0 0 * * *")
    expect(parseCronExpression("@midnight")?.expression).toBe("0 0 * * *")
    expect(parseCronExpression("@hourly")?.expression).toBe("0 * * * *")
})

it("rejects @every, timezone prefixes, seconds and malformed expressions", () => {
    expect(validateCronExpression("")).toBe("Cron expression is required")
    expect(validateCronExpression("   ")).toBe("Cron expression is required")
    expect(validateCronExpression("@every 5m")).toMatch(/@every is not supported/)
    expect(validateCronExpression("@reboot")).toMatch(/Unknown descriptor/)
    // Descriptors are exact-case.
    expect(validateCronExpression("@Daily")).toMatch(/Unknown descriptor/)
    expect(validateCronExpression("TZ=America/New_York 0 9 * * *")).toMatch(/timezone field/)
    expect(validateCronExpression("CRON_TZ=UTC 0 9 * * *")).toMatch(/timezone field/)
    expect(validateCronExpression("0 0 9 * * *")).toMatch(/Seconds are not supported/)
    expect(validateCronExpression("0 9 * *")).toMatch(/five fields/)
    expect(validateCronExpression("0 9 * * * * *")).toMatch(/five fields/)
    for (const expression of [
        "60 * * * *",
        "* 24 * * *",
        "* * 0 * *",
        "* * 32 * *",
        "* * * 13 *",
        "* * * * 7",
        "* * * FOO *",
        "* * * * FUNDAY",
        "*/0 * * * *",
        "*/10001 * * * *",
        "0-59/10001 * * * *",
        "5-1 * * * *",
        "1,,2 * * * *",
        "1/2/3 * * * *",
        "/5 * * * *",
        "1- * * * *",
        "a * * * *",
        "0 0 ? * *",
        // Name folding is ASCII-only: Unicode uppercase would fold the
        // long s in "ſun" to SUN and the dotless i in "frı" to FRI.
        "0 0 * * ſun",
        "0 0 * * frı",
        "0 0 * ſep *",
        "+5 * * * *",
        "*/+5 * * * *",
        "0 0 L * *",
    ]) {
        expect(validateCronExpression(expression), expression).not.toBeNull()
        expect(parseCronExpression(expression), expression).toBeNull()
    }
})

it("parses nothing for an empty, unknown-descriptor or timezone-prefixed expression", () => {
    expect(parseCronExpression("")).toBeNull()
    expect(parseCronExpression("   ")).toBeNull()
    expect(parseCronExpression("@reboot")).toBeNull()
    expect(parseCronExpression("TZ=UTC 0 9 * * *")).toBeNull()
    expect(parseCronExpression("CRON_TZ=UTC 0 9 * * *")).toBeNull()
})

it("rejects schedules with no occurrence, unless the day OR rule rescues them", () => {
    for (const expression of ["0 0 30 2 *", "0 0 31 2 *", "0 0 31 4 *", "0 0 31 4,6,9,11 *"]) {
        expect(validateCronExpression(expression), expression).toMatch(/never runs/)
    }
    // Both day fields restricted: Mondays in April/February occur even
    // though April 31 and February 30 do not.
    for (const expression of ["0 0 31 4 1", "0 0 30 2 MON", "0 0 29 2 *", "0 0 31 1,4 *"]) {
        expect(validateCronExpression(expression), expression).toBeNull()
    }
})

it("validates IANA timezones, treating empty as UTC and rejecting Local", () => {
    for (const timezone of ["", "UTC", "America/New_York", "Europe/London", "Asia/Kolkata"]) {
        expect(isValidTimezone(timezone), timezone).toBe(true)
        expect(validateTimezone(timezone), timezone).toBeNull()
    }
    expect(validateCronExpression("0 0 * * * ".repeat(40))).toMatch(/at most 256/)
    expect(validateTimezone("A".repeat(65))).toMatch(/at most 64/)
    for (const timezone of ["Local", "local", "Factory", "factory", "localtime", "Not/AZone", "+05:30", "America/New York"]) {
        expect(isValidTimezone(timezone), timezone).toBe(false)
        expect(validateTimezone(timezone), timezone).toMatch(/valid IANA timezone/)
    }
})

it("canonicalizes timezone case for submission", () => {
    expect(canonicalizeTimezone("america/new_york")).toBe("America/New_York")
    expect(canonicalizeTimezone("AMERICA/NEW_YORK")).toBe("America/New_York")
    expect(canonicalizeTimezone("utc")).toBe("UTC")
    expect(canonicalizeTimezone(" europe/london ")).toBe("Europe/London")
    expect(canonicalizeTimezone("")).toBe("UTC")
    expect(canonicalizeTimezone("America/New_York")).toBe("America/New_York")
    // Any-case input is accepted by validation in the first place.
    expect(validateTimezone("america/new_york")).toBeNull()
    expect(validateTimezone("utc")).toBeNull()
})

it("canonicalizes lowercase aliases the supported list omits, preserving stored names", () => {
    // The server rejects these exact-case mismatches even though Intl
    // validation accepts them, so submission must canonicalize them.
    for (const [input, expected] of [
        ["asia/kolkata", "Asia/Kolkata"],
        ["europe/kyiv", "Europe/Kyiv"],
        ["asia/kathmandu", "Asia/Kathmandu"],
        ["america/nuuk", "America/Nuuk"],
        ["america/argentina/buenos_aires", "America/Argentina/Buenos_Aires"],
        ["us/eastern", "America/New_York"],
        ["US/Eastern", "America/New_York"],
        ["canada/eastern", "America/Toronto"],
        ["zulu", "UTC"],
        ["etc/utc", "UTC"],
        ["gmt", "UTC"],
        ["GMT", "UTC"],
        ["Etc/UTC", "UTC"],
        ["etc/gmt+5", "Etc/GMT+5"],
        ["cet", "CET"],
    ] as const) {
        expect(validateTimezone(input), input).toBeNull()
        expect(canonicalizeTimezone(input), input).toBe(expected)
    }
    // Already-canonical stored names are preserved, not renamed to the
    // ICU alias Intl resolves them to (Asia/Kolkata, not Asia/Calcutta).
    for (const stored of ["Asia/Kolkata", "Europe/Kyiv", "Asia/Kathmandu", "CET", "EST"]) {
        expect(canonicalizeTimezone(stored), stored).toBe(stored)
    }
    // Unrecognized names pass through as typed for validation to reject.
    expect(canonicalizeTimezone("Not/AZone")).toBe("Not/AZone")
})

it("offers no duplicate alias entry when the current timezone is the stored name", () => {
    const all = timezoneOptions()
    expect(all).not.toBeNull()
    for (const [stored, icuAlias] of [
        ["Asia/Kolkata", "Asia/Calcutta"],
        ["Europe/Kyiv", "Europe/Kiev"],
        ["America/Argentina/Buenos_Aires", "America/Buenos_Aires"],
        ["Asia/Kathmandu", "Asia/Katmandu"],
        ["America/Nuuk", "America/Godthab"],
        ["Pacific/Kanton", "Pacific/Enderbury"],
    ] as const) {
        const options = timezoneOptions(stored)
        expect(options, stored).toContain(stored)
        expect(options, stored).not.toContain(icuAlias)
        // The stored name replaces its counterpart rather than joining it.
        expect(options, stored).toHaveLength(all!.length)
        expect(new Set(options).size, stored).toBe(options!.length)
    }
    // The ICU alias itself stays selectable when it is the current value.
    expect(timezoneOptions("Asia/Calcutta")).toContain("Asia/Calcutta")
    expect(timezoneOptions("Asia/Calcutta")).not.toContain("Asia/Kolkata")
    // Any-case current values canonicalize instead of duplicating.
    expect(timezoneOptions("asia/kolkata")).toContain("Asia/Kolkata")
    expect(timezoneOptions("asia/kolkata")).not.toContain("Asia/Calcutta")
    expect(timezoneOptions("us/eastern")).toEqual(all)
})

it("maps expressions to presets, with anything else custom", () => {
    expect(presetForCronExpression("* * * * *")).toBe("every-minute")
    expect(presetForCronExpression("0 * * * *")).toBe("hourly")
    expect(presetForCronExpression("@hourly")).toBe("hourly")
    expect(presetForCronExpression("0 0 * * *")).toBe("daily")
    expect(presetForCronExpression("@daily")).toBe("daily")
    expect(presetForCronExpression("0 0 * * 0")).toBe("weekly")
    expect(presetForCronExpression("0 0 1 * *")).toBe("monthly")
    expect(presetForCronExpression("*/5 * * * *")).toBe("custom")
})

it("describes common schedules and quotes uncommon ones", () => {
    expect(describeCronExpression("* * * * *")).toBe("every minute")
    expect(describeCronExpression("*/15 * * * *")).toBe("every 15 minutes")
    expect(describeCronExpression("0 * * * *")).toBe("every hour")
    expect(describeCronExpression("30 * * * *")).toBe("hourly at minute 30")
    expect(describeCronExpression("0 9 * * *")).toBe("daily at 09:00")
    expect(describeCronExpression("@weekly")).toBe("weekly on Sunday at 00:00")
    expect(describeCronExpression("0 9 * * MON-FRI")).toBe("weekdays at 09:00")
    expect(describeCronExpression("0 9 * * SAT,SUN")).toBe("weekends at 09:00")
    // Fixed times with no named cadence stay quoted: both day fields
    // restricted, an unnamed weekday set, several days of the month, and
    // yearly shapes with extra months, days or a weekday restriction.
    for (const expression of [
        "0 9 1 * MON",
        "0 9 * * MON,WED",
        "0 9 1,15 * *",
        "0 9 1,15 1 *",
        "0 9 1 1,2 *",
        "0 9 1 1 MON",
        "not cron",
    ]) {
        expect(describeCronExpression(expression), expression)
            .toBe(`on cron schedule "${expression}"`)
    }
    expect(describeCronExpression("30 2 1 * *")).toBe("monthly on day 1 at 02:30")
    expect(describeCronExpression("0 0 1 1 *")).toBe("yearly on January 1 at 00:00")
    expect(describeCronExpression("*/15 9-17 * * MON-FRI")).toBe('on cron schedule "*/15 9-17 * * MON-FRI"')
    // Steps that do not wrap exactly are not "every N minutes": */7 fires
    // at :56 then :00, and these lists are uneven across the hour.
    for (const expression of ["*/7 * * * *", "0,25,50 * * * *", "0,59 * * * *"]) {
        expect(describeCronExpression(expression), expression)
            .toBe(`on cron schedule "${expression}"`)
    }
    expect(describeCronExpression("0,20,40 * * * *")).toBe("every 20 minutes")
    expect(describeCronExpression("*/30 * * * *")).toBe("every 30 minutes")
    // An absent expression is a placeholder, not a quoted empty schedule.
    expect(describeCronExpression("")).toBe("No schedule")
    expect(describeCronExpression("   ")).toBe("No schedule")
})

it("finds the next run strictly after the given instant", () => {
    expect(nextCronRun("*/15 * * * *", "UTC", new Date("2026-01-01T00:07:30Z"))?.toISOString())
        .toBe("2026-01-01T00:15:00.000Z")
    // Exactly on an occurrence moves to the following one.
    expect(nextCronRun("0 0 * * *", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-02T00:00:00.000Z")
    expect(nextCronRun("@daily", "", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-02T00:00:00.000Z")
    expect(nextCronRun("0 0 29 2 *", "UTC", new Date("2025-03-01T00:00:00Z"))?.toISOString())
        .toBe("2028-02-29T00:00:00.000Z")
    expect(nextCronRun("0 0 31 2 *", "UTC", new Date("2026-01-01T00:00:00Z"))).toBeNull()
    // February 29 across the non-leap century year 2100 is almost eight
    // years out, within the twelve-year search.
    expect(nextCronRun("0 0 29 2 *", "UTC", new Date("2096-03-01T00:00:00Z"))?.toISOString())
        .toBe("2104-02-29T00:00:00.000Z")
    expect(nextCronRun("not cron", "UTC")).toBeNull()
    expect(nextCronRun("* * * * *", "Not/AZone")).toBeNull()
})

it("applies the day-of-month/day-of-week OR rule", () => {
    // 2026-01-01 is a Thursday; the 1st has passed, so the next match is
    // Monday 2026-01-05, before February 1.
    expect(nextCronRun("0 0 1 * MON", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-05T00:00:00.000Z")
    // With day-of-week unrestricted, only the day of month decides.
    expect(nextCronRun("0 0 1 * *", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-02-01T00:00:00.000Z")
    // "*/1" carries the star bit, so it is unrestricted too: Mondays only,
    // not every day under the OR rule.
    expect(nextCronRun("0 0 */1 * MON", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-05T00:00:00.000Z")
})

it("evaluates wall-clock time in the workflow timezone across DST", () => {
    // Friday 2026-03-06 10:00 EST; DST starts that Sunday, so Monday 09:00
    // EDT is 13:00Z rather than 14:00Z.
    expect(nextCronRun("0 9 * * MON-FRI", "America/New_York", new Date("2026-03-06T15:00:00Z"))?.toISOString())
        .toBe("2026-03-09T13:00:00.000Z")
    // Midnight in Kolkata is 18:30Z the previous day.
    expect(nextCronRun("@daily", "Asia/Kolkata", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-01T18:30:00.000Z")
})

it("skips spring-forward gaps and fires ambiguous fall-back times once", () => {
    // 02:30 does not exist in New York on 2026-03-08.
    expect(nextCronRun("30 2 * * *", "America/New_York", new Date("2026-03-08T05:00:00Z"))?.toISOString())
        .toBe("2026-03-09T06:30:00.000Z")
    // 01:30 happens twice in New York on 2026-11-01 (EDT, then EST) but
    // fires once, at the first instant: from inside the first pass the next
    // run is the following day, not the second 01:30.
    expect(nextCronRun("30 1 * * *", "America/New_York", new Date("2026-11-01T05:15:00Z"))?.toISOString())
        .toBe("2026-11-01T05:30:00.000Z")
    expect(nextCronRun("30 1 * * *", "America/New_York", new Date("2026-11-01T05:45:00Z"))?.toISOString())
        .toBe("2026-11-02T06:30:00.000Z")
    // Anchored inside the second pass (01:15 EST), the second 01:30 still
    // never fires: the ambiguous time occurs at its first instant only.
    expect(nextCronRun("30 1 * * *", "America/New_York", new Date("2026-11-01T06:15:00Z"))?.toISOString())
        .toBe("2026-11-02T06:30:00.000Z")
    // Every minute through fall-back: after 01:59 EDT the repeated hour is
    // skipped entirely, from either pass.
    expect(nextCronRun("* * * * *", "America/New_York", new Date("2026-11-01T05:59:00Z"))?.toISOString())
        .toBe("2026-11-01T07:00:00.000Z")
    expect(nextCronRun("* * * * *", "America/New_York", new Date("2026-11-01T06:30:00Z"))?.toISOString())
        .toBe("2026-11-01T07:00:00.000Z")
    expect(nextCronRun("* * * * *", "America/New_York", new Date("2026-11-01T05:30:00Z"))?.toISOString())
        .toBe("2026-11-01T05:31:00.000Z")
})

it("fires ambiguous times once in half-hour and three-quarter-hour DST zones", () => {
    // Lord Howe falls back 30 minutes on 2026-04-05 (02:00 +11 -> 01:30
    // +10:30), so 01:45 is ambiguous: first 14:45Z, second 15:15Z.
    expect(nextCronRun("45 1 * * *", "Australia/Lord_Howe", new Date("2026-04-04T14:00:00Z"))?.toISOString())
        .toBe("2026-04-04T14:45:00.000Z")
    // Anchored in the second pass (01:30 +10:30), no second 01:45.
    expect(nextCronRun("45 1 * * *", "Australia/Lord_Howe", new Date("2026-04-04T15:00:00Z"))?.toISOString())
        .toBe("2026-04-05T15:15:00.000Z")
    // Chatham falls back an hour on 2026-04-05 (03:45 +13:45 -> 02:45
    // +12:45), so 03:15 is ambiguous: first 13:30Z, second 14:30Z.
    expect(nextCronRun("15 3 * * *", "Pacific/Chatham", new Date("2026-04-04T13:00:00Z"))?.toISOString())
        .toBe("2026-04-04T13:30:00.000Z")
    expect(nextCronRun("15 3 * * *", "Pacific/Chatham", new Date("2026-04-04T14:00:00Z"))?.toISOString())
        .toBe("2026-04-05T14:30:00.000Z")
})

it("canonicalizes through Intl when supportedValuesOf is unavailable", async () => {
    const original = Intl.supportedValuesOf
    ;(Intl as { supportedValuesOf?: unknown }).supportedValuesOf = undefined
    vi.resetModules()
    try {
        const fresh = await import("./cron-schedule")
        expect(fresh.timezoneOptions()).toBeNull()
        expect(fresh.timezoneOptions("Asia/Kolkata")).toBeNull()
        expect(fresh.canonicalizeTimezone("utc")).toBe("UTC")
        expect(fresh.canonicalizeTimezone("")).toBe("UTC")
        expect(fresh.canonicalizeTimezone("america/new_york")).toBe("America/New_York")
        expect(fresh.canonicalizeTimezone("asia/kolkata")).toBe("Asia/Kolkata")
        expect(fresh.canonicalizeTimezone("zulu")).toBe("UTC")
    } finally {
        Intl.supportedValuesOf = original
        vi.resetModules()
    }
})

it("offers no timezone list when supportedValuesOf throws", async () => {
    const original = Intl.supportedValuesOf
    ;(Intl as { supportedValuesOf?: unknown }).supportedValuesOf = () => {
        throw new Error("unsupported")
    }
    vi.resetModules()
    try {
        const fresh = await import("./cron-schedule")
        expect(fresh.timezoneOptions()).toBeNull()
        expect(fresh.canonicalizeTimezone("utc")).toBe("UTC")
    } finally {
        Intl.supportedValuesOf = original
        vi.resetModules()
    }
})

it("falls back to UTC when the browser reports no timezone or Intl fails", async () => {
    const original = Intl.DateTimeFormat
    const stub = (implementation: unknown) => {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = implementation
    }
    vi.resetModules()
    try {
        // Fresh module, so the canonical-formatter cache starts empty and
        // the stub below is what canonicalizeTimezone actually sees,
        // whatever alias an earlier test already cached.
        const fresh = await import("./cron-schedule")
        stub(function () {
            return { resolvedOptions: () => ({ timeZone: "" }) }
        })
        expect(fresh.browserTimezone()).toBe("UTC")
        // A name the supported list omits is left as typed when Intl
        // canonicalizes it to no zone at all; validation judges it later.
        expect(fresh.canonicalizeTimezone("us/central")).toBe("us/central")
        stub(function () {
            throw new Error("no Intl data")
        })
        expect(fresh.browserTimezone()).toBe("UTC")
    } finally {
        stub(original)
        vi.resetModules()
    }
})

it("does not cache a failed canonicalization, so a later call retries Intl", async () => {
    const original = Intl.DateTimeFormat
    vi.resetModules()
    try {
        // Fresh module, so no earlier test has cached this alias either way.
        const fresh = await import("./cron-schedule")
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = function () {
            throw new Error("missing locale data")
        }
        // Left as typed while Intl cannot build the alias's formatter...
        expect(fresh.canonicalizeTimezone("us/central")).toBe("us/central")
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
        // ...and canonicalized once Intl works again: the failure was not
        // cached, so this call builds the formatter afresh.
        expect(fresh.canonicalizeTimezone("us/central")).toBe("America/Chicago")
    } finally {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
        vi.resetModules()
    }
})

it("formats schedules and next runs, defaulting an omitted timezone to UTC", () => {
    expect(formatWorkflowSchedule("0 9 * * *", undefined)).toBe("daily at 09:00 (UTC)")
    expect(formatWorkflowSchedule("0 9 * * *", "  ")).toBe("daily at 09:00 (UTC)")
    expect(formatWorkflowSchedule(undefined, undefined)).toBe("No schedule")
    expect(formatWorkflowSchedule("", "UTC")).toBe("No schedule")
    const from = new Date("2026-01-01T00:00:00Z")
    expect(formatNextWorkflowRun(undefined, undefined, from)).toBeNull()
    expect(formatNextWorkflowRun("0 9 * * *", "", from)).toContain("09:00")
    expect(formatNextWorkflowRun("0 9 * * *", "America/New_York", from)).toContain("09:00")
})

it("falls back to an ISO timestamp when the display formatter cannot be built", () => {
    const from = new Date("2026-01-01T00:00:00Z")
    // Warm the validity and wall-clock formatter caches nextCronRun relies
    // on, so only building the display formatter can fail below. London in
    // January is GMT, so the next 09:00 run is 09:00Z.
    expect(isValidTimezone("Europe/London")).toBe(true)
    expect(nextCronRun("0 9 * * *", "Europe/London", from)?.toISOString())
        .toBe("2026-01-01T09:00:00.000Z")
    const original = Intl.DateTimeFormat
    ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = function () {
        throw new Error("missing locale data")
    }
    try {
        expect(formatNextWorkflowRun("0 9 * * *", "Europe/London", from))
            .toBe("2026-01-01T09:00:00.000Z")
    } finally {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
    }
})
