import { expect, it, vi } from "vitest"
import {
    canonicalizeTimezone,
    cronPresets,
    cronScheduleOccurrenceWarningMessage,
    cronSchedulePreviewUnavailableMessage,
    cronScheduleRetainedTimezoneMessage,
    cronDayRuleExplanation,
    describeCronExpression,
    hasCronCalendarOccurrence,
    isValidTimezone,
    parseCronExpression,
    presetForCronExpression,
    timezoneOptions,
    validateCronExpression,
    validateCronExpressionSyntax,
    validateTimezone,
} from "./cron-schedule"
import { formatCronOccurrence } from "./workflow-schedule"
import cronExpressionCases from "./cron-expression-cases.json"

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

it("accepts day-of-week 7 as Sunday, canonicalized to 0", () => {
    for (const [expression, daysOfWeek] of [
        ["0 0 * * 7", [0]],
        ["0 0 * * 0,7", [0]],
        ["0 0 * * 5-7", [0, 5, 6]],
        ["0 0 * * 0-7", [0, 1, 2, 3, 4, 5, 6]],
        ["0 0 * * 1-7", [0, 1, 2, 3, 4, 5, 6]],
        ["0 0 * * 6,7", [0, 6]],
        ["0 0 * * 7-7", [0]],
        // Ranges step positionally through 7, the day after Saturday,
        // before it canonicalizes to Sunday.
        ["0 0 * * 5-7/2", [0, 5]],
        ["0 0 * * 1-7/2", [0, 1, 3, 5]],
        // "*" steps over the canonical 0-6 span.
        ["0 0 * * */2", [0, 2, 4, 6]],
        ["0 0 * * */7", [0]],
        // A single value with a step also runs over canonical values
        // from the canonical start: 7/2 is SUN/2 is 0/2, 1/2 is
        // Mon/Wed/Fri with no Sunday from the alias value 7, and 5/2
        // is Friday alone.
        ["0 0 * * 7/2", [0, 2, 4, 6]],
        ["0 0 * * SUN/2", [0, 2, 4, 6]],
        ["0 0 * * 0/2", [0, 2, 4, 6]],
        ["0 0 * * 1/2", [1, 3, 5]],
        ["0 0 * * 5/2", [5]],
        ["0 0 * * FRI/2", [5]],
    ] as const) {
        expect(validateCronExpression(expression), expression).toBeNull()
        expect(parseCronExpression(expression)?.daysOfWeek, expression).toEqual(daysOfWeek)
    }
    expect(validateCronExpression("0 0 * * 8")).toMatch(/allowed 0-7 or SUN-SAT/)
    // Equivalence and descriptions see the canonical Sunday, not a
    // distinct eighth day.
    expect(presetForCronExpression("0 0 * * 7")).toBe("weekly")
    expect(presetForCronExpression("0 0 * * 0-7")).toBe("daily")
    expect(presetForCronExpression("0 0 * * 1-7")).toBe("daily")
    // Go Unicode lowercase folds U+0130 (İ) to i, so the server
    // accepts this Friday spelling and the dashboard must too, or
    // an API-created workflow becomes uneditable here. U+0085
    // separates fields in Go whitespace likewise.
    expect(parseCronExpression("0 9 * * FRİ")?.daysOfWeek).toEqual([5])
    expect(parseCronExpression("0 9 * * MON-FRİ")?.daysOfWeek).toEqual([1, 2, 3, 4, 5])
    expect(validateCronExpression("0\u00859 * * *")).toBeNull()
    expect(parseCronExpression("\u0085@daily")?.expression).toBe("0 0 * * *")
    expect(describeCronExpression("0 9 * * 7")).toBe("weekly on Sunday at 09:00")
    expect(describeCronExpression("0 9 * * 6,7")).toBe("weekends at 09:00")
    expect(describeCronExpression("0 9 * * 0,7")).toBe("weekly on Sunday at 09:00")
})

it("rejects @every, timezone prefixes, seconds and malformed expressions", () => {
    expect(validateCronExpression("")).toBe("Cron expression is required")
    expect(validateCronExpression("   ")).toBe("Cron expression is required")
    expect(validateCronExpression("@every 5m")).toMatch(/@every is not supported/)
    expect(validateCronExpression("@EVERY 5m")).toMatch(/@every is not supported/)
    // The 256 limit counts UTF-8 bytes like the server: this list
    // is 252 UTF-16 units but 282 bytes, so it must reject here
    // rather than pass the form and fail on save.
    const dottedList = `0 9 * * ${Array.from({ length: 60 }, () => "FRİ").join(",")}`
    expect(dottedList.length).toBeLessThanOrEqual(256)
    expect(validateCronExpression(dottedList)).toBe("Cron expression must be at most 256 bytes")
    // Presentation agrees at the boundary: the full-cover weekday
    // spellings in the shared fixture are daily at 255 and 256
    // normalized bytes, and custom (unparseable here, rejected by
    // wallcron) at 257, never a daily preset the form then refuses.
    const boundary = (step: string) =>
        `0 0 1-31 * ${[...Array.from({ length: 46 }, () => "FRİ"), `FRİ/${step}`, "SUN-SAT"].join(",")}`
    for (const [step, bytes] of [["1", 255], ["12", 256]] as const) {
        expect(new TextEncoder().encode(boundary(step)).length).toBe(bytes)
        expect(parseCronExpression(boundary(step))).not.toBeNull()
        expect(presetForCronExpression(boundary(step))).toBe("daily")
        expect(validateCronExpressionSyntax(boundary(step))).toBeNull()
    }
    expect(new TextEncoder().encode(boundary("123")).length).toBe(257)
    expect(parseCronExpression(boundary("123"))).toBeNull()
    expect(presetForCronExpression(boundary("123"))).toBe("custom")
    expect(validateCronExpressionSyntax(boundary("123")))
        .toBe("Cron expression must be at most 256 bytes")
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
        "* * * * 8",
        "* * * * 5-8",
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
        // Name folding matches Go lowercase: only U+0130 folds into
        // these names. Unicode uppercase would also fold the long
        // s in "ſun" to SUN and the dotless i in "frı" to FRI,
        // which the server rejects.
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

it("rejects schedules with no calendar occurrence, unless the day OR rule rescues them", () => {
    for (const expression of [
        "0 0 30 2 *", "0 0 31 2 *", "0 0 31 4 *", "0 0 31 4,6,9,11 *",
        // A stepped star day-of-week is a star field, so the AND rule
        // applies and no weekday rescues the impossible date: April has
        // no 31st on a Sunday (*/7) or any day, February no 30th.
        "0 0 31 4 */7", "0 0 30 2 */2", "0 0 31 2,4,6,9,11 */7",
    ]) {
        expect(hasCronCalendarOccurrence(expression), expression).toBe(false)
        expect(validateCronExpression(expression), expression).toMatch(/never runs/)
        // Calendar impossibility is timezone-independent: the same
        // rejection in any zone, naming that zone.
        expect(validateCronExpression(expression, "Australia/Sydney"), expression)
            .toMatch(/never runs in Australia\/Sydney/)
    }
    // Both day fields restricted: Mondays in April/February occur even
    // though April 31 and February 30 do not.
    for (const expression of ["0 0 31 4 1", "0 0 30 2 MON", "0 0 29 2 *", "0 0 31 1,4 *"]) {
        expect(hasCronCalendarOccurrence(expression), expression).toBe(true)
        expect(validateCronExpression(expression), expression).toBeNull()
    }
    // Sparse but real under the AND rule: February 29 Sundays are up to
    // forty years apart, and February 1 Mondays occur (2027, then 2038).
    for (const expression of ["0 0 29 2 */7", "0 0 */31 2 MON"]) {
        expect(hasCronCalendarOccurrence(expression), expression).toBe(true)
        expect(validateCronExpression(expression), expression).toBeNull()
    }
    expect(hasCronCalendarOccurrence("not cron")).toBe(false)
})

it("does not reject schedules that never occur in their timezone per preview data", () => {
    // October 1 is a Sunday only in years when it is the first Sunday of
    // October, which is exactly when Australia/Sydney springs forward
    // 02:00 -> 03:00, so 02:30 that day never occurs in that zone. That
    // judgement rests on timezone data: the preview's embedded data
    // can differ from the server's and show no occurrence for a
    // schedule the server accepts, so validation must not block it.
    // The calendar occurrence exists, the preview warns advisedly,
    // and the server
    // rejects it on save if it genuinely never occurs there.
    const expression = "30 2 */100 10 */7"
    expect(validateCronExpressionSyntax(expression)).toBeNull()
    expect(hasCronCalendarOccurrence(expression)).toBe(true)
    expect(validateCronExpression(expression)).toBeNull()
    expect(validateCronExpression(expression, "UTC")).toBeNull()
    expect(validateCronExpression(expression, "Australia/Sydney")).toBeNull()
    expect(validateCronExpression(expression, "australia/sydney")).toBeNull()
    expect(cronScheduleOccurrenceWarningMessage("Australia/Sydney")).toBe(
        "The schedule preview shows no occurrence of this schedule in Australia/Sydney, so it may never run there. You can still save; the server confirms the schedule on save and rejects it if it never runs there.",
    )
    // The same wall time on an ordinary Sydney day does occur, and an
    // invalid zone is a timezone error, not a never-runs claim.
    expect(validateCronExpression("30 2 * * *", "Australia/Sydney")).toBeNull()
    expect(validateCronExpression("0 0 * * *", "Not/AZone")).toMatch(/valid IANA timezone/)
    expect(validateCronExpression("0 0 * * *", "")).toBeNull()
    // Syntax alone does not judge occurrence: February 30 parses.
    expect(validateCronExpressionSyntax("0 0 30 2 *")).toBeNull()
    expect(validateCronExpressionSyntax("60 * * * *")).toMatch(/Invalid minute field/)
})

it("does not reject an all-gap schedule whose every minute falls in the spring-forward gap", () => {
    // Every minute of 02:00 on the first Sunday of October (day-of-month
    // 1-7 AND Sunday under the stepped star field) is inside Sydney's
    // 02:00 -> 03:00 spring-forward gap, every year of the search. The
    // dates occur on the calendar, so this is timezone-dependent and
    // left to the server, not blocked by preview timezone data.
    const expression = "* 2 1-7 10 */7"
    expect(hasCronCalendarOccurrence(expression)).toBe(true)
    expect(validateCronExpression(expression, "Australia/Sydney")).toBeNull()
    expect(validateCronExpression(expression, "UTC")).toBeNull()
})

it("treats prototype-chain names as ordinary invalid expressions", () => {
    // The descriptor lookup must not resolve these through
    // Object.prototype: each is a validation error, never a TypeError.
    for (const expression of ["constructor", "toString", "__proto__", "hasOwnProperty", "valueOf"]) {
        expect(validateCronExpression(expression), expression).toMatch(/five fields/)
        expect(parseCronExpression(expression), expression).toBeNull()
        expect(presetForCronExpression(expression), expression).toBe("custom")
        expect(describeCronExpression(expression), expression)
            .toBe(`on cron schedule "${expression}"`)
    }
})

it("validates IANA timezones, treating empty as UTC and rejecting Local", () => {
    expect(cronSchedulePreviewUnavailableMessage("America/Coyhaique"))
        .toContain("preview is unavailable for America/Coyhaique")
    expect(cronSchedulePreviewUnavailableMessage("America/Coyhaique"))
        .toContain("You can still save")
    expect(cronScheduleRetainedTimezoneMessage("America/New_Zone"))
        .toContain("server may reject")
    expect(cronScheduleRetainedTimezoneMessage("America/New_Zone"))
        .toContain("Select a listed timezone")
    for (const timezone of ["", "UTC", "America/New_York", "Europe/London", "Asia/Kolkata", "America/Coyhaique"]) {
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
    // Submission canonicalizes any-case names and aliases to the
    // stored spelling, matching the server's canonicalization.
    for (const [input, expected] of [
        ["asia/kolkata", "Asia/Kolkata"],
        ["europe/kyiv", "Europe/Kyiv"],
        ["asia/kathmandu", "Asia/Kathmandu"],
        ["america/nuuk", "America/Nuuk"],
        ["america/argentina/buenos_aires", "America/Argentina/Buenos_Aires"],
        ["Asia/Calcutta", "Asia/Kolkata"],
        ["asia/calcutta", "Asia/Kolkata"],
        ["us/eastern", "America/New_York"],
        ["US/Eastern", "America/New_York"],
        ["canada/eastern", "America/Toronto"],
        ["zulu", "UTC"],
        ["etc/utc", "UTC"],
        ["gmt", "UTC"],
        ["GMT", "UTC"],
        ["Etc/UTC", "UTC"],
        ["etc/gmt+5", "Etc/GMT+5"],
        // Deployment-profile aliases: merged names canonicalize to the
        // stored zone, matching the server (Africa/Accra is a link to
        // Africa/Abidjan in the image tzdata, not a separate zone).
        ["cet", "Europe/Brussels"],
        ["est", "America/Panama"],
        ["africa/accra", "Africa/Abidjan"],
        ["Africa/Accra", "Africa/Abidjan"],
    ] as const) {
        expect(validateTimezone(input), input).toBeNull()
        expect(canonicalizeTimezone(input), input).toBe(expected)
    }
    // Already-canonical stored names are preserved, not renamed to the
    // ICU alias Intl resolves them to (Asia/Kolkata, not Asia/Calcutta).
    for (const stored of ["Asia/Kolkata", "Europe/Kyiv", "Asia/Kathmandu", "Africa/Abidjan", "Europe/Brussels", "America/Panama"]) {
        expect(canonicalizeTimezone(stored), stored).toBe(stored)
    }
    // Unrecognized names pass through as typed for validation to reject.
    expect(canonicalizeTimezone("Not/AZone")).toBe("Not/AZone")
})

it("keeps catalog zones Intl canonicalizes to a different name selectable as stored", () => {
    // Browsers' Intl data canonicalizes Europe/Kyiv to Europe/Kiev,
    // Asia/Kolkata to Asia/Calcutta, Asia/Kathmandu to Asia/Katmandu
    // and America/Nuuk to America/Godthab. Those Intl spellings are
    // aliases in the catalog, whose canonical names are what the
    // server stores, so validation, submission canonicalization and
    // the picker must follow the catalog, never Intl's resolved name:
    // a stored Kyiv must not silently become Kiev, and each catalog
    // name must stay selectable on its own.
    for (const zone of ["Europe/Kyiv", "Asia/Kolkata", "Asia/Kathmandu", "America/Nuuk"]) {
        expect(isValidTimezone(zone), zone).toBe(true)
        expect(validateTimezone(zone), zone).toBeNull()
        expect(canonicalizeTimezone(zone), zone).toBe(zone)
        expect(canonicalizeTimezone(zone.toLowerCase()), zone).toBe(zone)
        expect(timezoneOptions(zone), zone).toContain(zone)
        expect(timezoneOptions(zone).filter((option) => option === zone), zone).toHaveLength(1)
    }
})

it("offers the catalog zones, retaining a stored zone the catalog omits", () => {
    const all = timezoneOptions()
    expect(all).toContain("UTC")
    expect(all).toContain("America/Coyhaique")
    expect(all).toContain("Asia/Kolkata")
    // Aliases are accepted input but not selectable entries: the picker
    // offers the canonical name the server stores.
    expect(all).not.toContain("Asia/Calcutta")
    expect(all).not.toContain("US/Eastern")
    expect(all).not.toContain("Etc/UTC")
    expect(new Set(all).size).toBe(all.length)
    // A current alias or any-case value canonicalizes into the list
    // instead of duplicating it.
    expect(timezoneOptions("Asia/Calcutta")).toEqual(all)
    expect(timezoneOptions("asia/kolkata")).toEqual(all)
    expect(timezoneOptions("us/eastern")).toEqual(all)
    expect(timezoneOptions("America/Coyhaique")).toEqual(all)
    // A stored name from newer server tzdata than the catalog stays
    // visible and selectable rather than silently changing.
    const retained = timezoneOptions("America/New_Zone")
    expect(retained).toContain("America/New_Zone")
    expect(retained).toHaveLength(all.length + 1)
    // The retained stored zone stays selectable after switching away.
    expect(timezoneOptions("Europe/London", "America/New_Zone")).toContain("America/New_Zone")
    expect(canonicalizeTimezone("america/new_zone", "America/New_Zone")).toBe("America/New_Zone")
})

it("maps expressions to presets, with anything else custom", () => {
    expect(presetForCronExpression("* * * * *")).toBe("every-minute")
    expect(presetForCronExpression("0 * * * *")).toBe("hourly")
    expect(presetForCronExpression("@hourly")).toBe("hourly")
    expect(presetForCronExpression("0 0 * * *")).toBe("daily")
    expect(presetForCronExpression("@daily")).toBe("daily")
    expect(presetForCronExpression("0 0 * * 0")).toBe("weekly")
    expect(presetForCronExpression("0 0 1 * *")).toBe("monthly")
    expect(presetForCronExpression("*/5 * * * *")).toBe("every-5-minutes")
    expect(presetForCronExpression("*/10 * * * *")).toBe("every-10-minutes")
    expect(presetForCronExpression("*/15 * * * *")).toBe("every-15-minutes")
    expect(presetForCronExpression("*/30 * * * *")).toBe("every-30-minutes")
    expect(presetForCronExpression("*/20 * * * *")).toBe("custom")
    // Every preset round-trips: choosing it writes an expression the
    // detector maps back to the same preset, labels included.
    for (const preset of cronPresets) {
        if (preset.expression) {
            expect(presetForCronExpression(preset.expression), preset.value).toBe(preset.value)
        }
    }
    expect(cronPresets.filter((preset) => preset.value.startsWith("every-") && preset.value !== "every-minute")
        .map((preset) => [preset.label, preset.expression])).toEqual([
        ["Every 5 minutes", "*/5 * * * *"],
        ["Every 10 minutes", "*/10 * * * *"],
        ["Every 15 minutes", "*/15 * * * *"],
        ["Every 30 minutes", "*/30 * * * *"],
    ])
    expect(presetForCronExpression("constructor")).toBe("custom")
    // A restricted month is no preset, and neither is a fixed day of the
    // month other than the first.
    expect(presetForCronExpression("@yearly")).toBe("custom")
    expect(presetForCronExpression("0 0 2 * *")).toBe("custom")
    // Full-cover sets are equivalent to "*", subject to the day rule:
    // 1-31 with a restricted Sunday ORs to daily, while the stepped
    // Sunday star field ANDs to weekly.
    expect(presetForCronExpression("* * 1-31 1-12 0-6")).toBe("every-minute")
    // Fold mode is part of equivalence: a minute or hour star fires at
    // both instants of an ambiguous wall time, so the same value sets
    // spelled with neither star are a different schedule, while one
    // star on either field preserves the preset.
    expect(presetForCronExpression("0-59 * * * *")).toBe("every-minute")
    expect(presetForCronExpression("* 0-23 * * *")).toBe("every-minute")
    expect(presetForCronExpression("0-59 0-23 * * *")).toBe("custom")
    expect(presetForCronExpression("0,5,10,15,20,25,30,35,40,45,50,55 * * * *")).toBe("every-5-minutes")
    expect(presetForCronExpression("*/5 0-23 * * *")).toBe("every-5-minutes")
    expect(presetForCronExpression("0,5,10,15,20,25,30,35,40,45,50,55 0-23 * * *")).toBe("custom")
    expect(presetForCronExpression("0 */1 * * *")).toBe("hourly")
    expect(presetForCronExpression("*/60 * * * *")).toBe("hourly")
    expect(presetForCronExpression("0 0-23 1-31 * 0-6")).toBe("custom")
    // And the fixed-time presets fire once, so a star spelling of the
    // same single time, which repeats an ambiguous midnight, is custom.
    expect(presetForCronExpression("*/60 */24 * * *")).toBe("custom")
    expect(presetForCronExpression("*/60 0 * * 0")).toBe("custom")
    expect(presetForCronExpression("0 0 1-31 * *")).toBe("daily")
    expect(presetForCronExpression("0 0 * * 0-6")).toBe("daily")
    expect(presetForCronExpression("0 0 1-31 * 0")).toBe("daily")
    expect(presetForCronExpression("0 0 1-31 * */7")).toBe("weekly")
    expect(presetForCronExpression("0 0 */31 * 0-6")).toBe("monthly")
    expect(presetForCronExpression("0 0 1 * 0-6")).toBe("daily")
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
    expect(describeCronExpression("0 0 28 * *")).toBe("monthly on day 28 at 00:00")
    // Days 29-31 do not occur every month, so no monthly cadence label.
    for (const day of [29, 30, 31]) {
        expect(describeCronExpression(`0 0 ${day} * *`))
            .toBe(`on day ${day} of each month that has one at 00:00`)
    }
    expect(describeCronExpression("0 0 1 1 *")).toBe("yearly on January 1 at 00:00")
    // A yearly cadence needs the date to exist every year: April 31 and
    // February 30 stay quoted, and February 29 is labelled with the leap
    // years it actually runs in rather than as yearly. A stepped star
    // day-of-week covering every day ("*/1") is the same schedule; a
    // restricted Sunday (OR rule: February Sundays or the 29th) and a
    // stepped Sunday star field (AND rule: February 29 Sundays only)
    // are different schedules and stay quoted.
    for (const expression of ["0 0 31 4 *", "0 0 30 2 *", "0 0 31 2 *", "0 0 31 6 *", "0 0 29 2 SUN", "0 0 29 2 */7"]) {
        expect(describeCronExpression(expression), expression)
            .toBe(`on cron schedule "${expression}"`)
    }
    expect(describeCronExpression("0 0 29 2 *")).toBe("on February 29 in leap years at 00:00")
    expect(describeCronExpression("0 0 29 2 */1")).toBe("on February 29 in leap years at 00:00")
    expect(describeCronExpression("0 0 28 2 *")).toBe("yearly on February 28 at 00:00")
    expect(describeCronExpression("0 0 29 1 *")).toBe("yearly on January 29 at 00:00")
    expect(describeCronExpression("0 0 30 4 *")).toBe("yearly on April 30 at 00:00")
    expect(describeCronExpression("0 0 31 1 *")).toBe("yearly on January 31 at 00:00")
    expect(describeCronExpression("*/15 9-17 * * MON-FRI")).toBe('on cron schedule "*/15 9-17 * * MON-FRI"')
    // Steps that do not wrap exactly are not "every N minutes": */7 fires
    // at :56 then :00, and these lists are uneven across the hour.
    for (const expression of ["*/7 * * * *", "0,25,50 * * * *", "0,59 * * * *"]) {
        expect(describeCronExpression(expression), expression)
            .toBe(`on cron schedule "${expression}"`)
    }
    expect(describeCronExpression("0,20,40 * * * *")).toBe("every 20 minutes")
    expect(describeCronExpression("*/30 * * * *")).toBe("every 30 minutes")
    // A stepped star day field only matches some days, so it is not a
    // named cadence even though it carries the star bit.
    for (const expression of ["0 9 */2 * MON", "0 9 1 * */2", "* * */2 * *", "0 9 */2 * *"]) {
        expect(describeCronExpression(expression), expression)
            .toBe(`on cron schedule "${expression}"`)
    }
    // Cadence labels distinguish fold mode too: without a minute or
    // hour star the repeated fall-back hour is skipped, and a star
    // spelling of one fixed time repeats an ambiguous midnight.
    for (const expression of ["0 0-23 * * *", "0-59 0-23 * * *", "0,15,30,45 0-23 * * *", "*/60 */24 * * *"]) {
        expect(describeCronExpression(expression), expression)
            .toBe(`on cron schedule "${expression}"`)
    }
    expect(describeCronExpression("0,15,30,45 * * * *")).toBe("every 15 minutes")
    expect(describeCronExpression("*/15 0-23 * * *")).toBe("every 15 minutes")
    // Full-cover sets describe by their day-rule outcome.
    expect(describeCronExpression("0 9 1-31 * MON")).toBe("daily at 09:00")
    expect(describeCronExpression("0 9 * * 0-6")).toBe("daily at 09:00")
    expect(describeCronExpression("0 9 1-31 * */7")).toBe("weekly on Sunday at 09:00")
    expect(describeCronExpression("0 9 */31 * 0-6")).toBe("monthly on day 1 at 09:00")
})

it("validates and canonicalizes catalog zones Intl cannot resolve", async () => {
    // America/Coyhaique was added in tzdata 2025b; a browser on older
    // data throws for it in Intl. It is in the server-aligned catalog,
    // so validation, canonicalization and the picker must not consult
    // Intl. The preview resolves it from embedded timezone data and
    // returns its UTC offset, so rendering needs no Intl rules.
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
        const fresh = await import("./cron-schedule")
        expect(fresh.isValidTimezone("America/Coyhaique")).toBe(true)
        expect(fresh.validateTimezone("america/coyhaique")).toBeNull()
        expect(fresh.validateCronExpression("0 0 * * *", "America/Coyhaique")).toBeNull()
        expect(fresh.canonicalizeTimezone("america/coyhaique")).toBe("America/Coyhaique")
        expect(fresh.timezoneOptions("America/Coyhaique")).toContain("America/Coyhaique")
    } finally {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
        vi.resetModules()
    }
})

it("falls back to UTC when the browser reports no or an unknown timezone", async () => {
    const original = Intl.DateTimeFormat
    const stub = (implementation: unknown) => {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = implementation
    }
    vi.resetModules()
    try {
        const fresh = await import("./cron-schedule")
        stub(function () {
            return { resolvedOptions: () => ({ timeZone: "" }) }
        })
        expect(fresh.browserTimezone()).toBe("UTC")
        stub(function () {
            return { resolvedOptions: () => ({ timeZone: "America/New_Zone" }) }
        })
        // A browser zone the catalog does not know would be rejected by
        // validation as a default, so it falls back instead.
        expect(fresh.browserTimezone()).toBe("UTC")
        stub(function () {
            return { resolvedOptions: () => ({ timeZone: "Asia/Calcutta" }) }
        })
        // Alias spellings canonicalize to the stored catalog name.
        expect(fresh.browserTimezone()).toBe("Asia/Kolkata")
        stub(function () {
            throw new Error("no Intl data")
        })
        expect(fresh.browserTimezone()).toBe("UTC")
        // Canonicalization is catalog-based and needs no Intl at all.
        expect(fresh.canonicalizeTimezone("us/central")).toBe("America/Chicago")
        expect(fresh.isValidTimezone("America/Coyhaique")).toBe(true)
    } finally {
        stub(original)
        vi.resetModules()
    }
})

it("formats cron occurrences as wall-clock time in the workflow timezone", () => {
    expect(formatCronOccurrence(new Date("2026-01-01T09:00:00Z"), "UTC", 0)).toContain("09:00")
    expect(formatCronOccurrence(new Date("2026-01-01T09:00:00Z"), "UTC", 0)).toContain("(UTC)")
    const newYork = formatCronOccurrence(
        new Date("2026-01-01T14:00:00Z"), "America/New_York", -5 * 3600,
    )
    expect(newYork).toContain("09:00")
    expect(newYork).toContain("(America/New_York)")
    // A sparse schedule's occurrence decades out formats the same way.
    expect(formatCronOccurrence(new Date("2060-02-29T00:00:00Z"), "UTC", 0)).toContain("2060")
})

it("renders from the preview offset when Intl rules for the zone are stale", async () => {
    // America/Asuncion stayed on permanent daylight time from
    // tzdata 2024b, so the preview computes 09:00 there as
    // 12:00 UTC with a -03:00 offset. A browser whose Intl data
    // predates that change recognizes the zone but renders the
    // instant as 08:00. The stub reproduces that stale rendering
    // for any non-UTC zone; the offset must win.
    const original = Intl.DateTimeFormat
    ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = function (
        locales?: string | string[],
        options?: Intl.DateTimeFormatOptions,
    ) {
        if (options?.timeZone && options.timeZone !== "UTC") {
            const stale = new original(locales, { ...options, timeZone: "UTC" })
            return {
                format: (date: Date) => stale.format(new Date(date.getTime() - 4 * 3600_000)),
            }
        }
        return new original(locales, options)
    }
    vi.resetModules()
    try {
        const fresh = await import("./workflow-schedule")
        const rendered = fresh.formatCronOccurrence(
            new Date("2027-07-01T12:00:00Z"), "America/Asuncion", -3 * 3600,
        )
        expect(rendered).toContain("09:00")
        expect(rendered).toContain("(America/Asuncion)")
    } finally {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
        vi.resetModules()
    }
})

it("falls back to an ISO wall time when the display formatter cannot be built", async () => {
    // With no locale data at all, the shifted instant's ISO form
    // is still the schedule zone's wall time and keeps its label.
    const original = Intl.DateTimeFormat
    ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = function () {
        throw new Error("missing locale data")
    }
    vi.resetModules()
    try {
        const fresh = await import("./workflow-schedule")
        expect(fresh.formatCronOccurrence(
            new Date("2026-01-01T00:00:00Z"), "Australia/Sydney", 11 * 3600,
        )).toBe("2026-01-01T11:00:00 (Australia/Sydney)")
    } finally {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
        vi.resetModules()
    }
})

it("explains the AND/OR day rule only when both day fields participate", () => {
    expect(cronDayRuleExplanation("0 0 */2 * MON")).toContain("AND")
    expect(cronDayRuleExplanation("0 0 1 * MON")).toContain("OR")
    expect(cronDayRuleExplanation("0 9 * * MON-FRI")).toBeNull()
    expect(cronDayRuleExplanation("not cron")).toBeNull()
})

it("agrees with the wallcron grammar on the shared differential cases", () => {
    // The same fixture is pinned to wallcron.Parse by
    // TestCronExpressionCasesMatchWallcron in
    // internal/pkg/schedulepreview, so the presentation parser
    // and the engine cannot drift apart on these expressions.
    for (const expression of cronExpressionCases.valid) {
        expect(validateCronExpressionSyntax(expression), expression).toBeNull()
        expect(parseCronExpression(expression), expression).not.toBeNull()
    }
    for (const expression of cronExpressionCases.invalid) {
        expect(validateCronExpressionSyntax(expression), expression).not.toBeNull()
        expect(parseCronExpression(expression), expression).toBeNull()
    }
})
