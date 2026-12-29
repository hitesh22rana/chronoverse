import { expect, it, vi } from "vitest"
import {
    canBrowserPreviewTimezone,
    canonicalizeTimezone,
    cronPresets,
    cronScheduleOccurrenceWarningMessage,
    cronSchedulePreviewUnavailableMessage,
    cronScheduleRetainedTimezoneMessage,
    cronDayRuleExplanation,
    describeCronExpression,
    hasCronCalendarOccurrence,
    isValidTimezone,
    nextCronRun,
    parseCronExpression,
    presetForCronExpression,
    timezoneOptions,
    validateCronExpression,
    validateCronExpressionSyntax,
    validateTimezone,
} from "./cron-schedule"
import { formatNextCronOccurrence } from "./workflow-schedule"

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
    expect(describeCronExpression("0 9 * * 7")).toBe("weekly on Sunday at 09:00")
    expect(describeCronExpression("0 9 * * 6,7")).toBe("weekends at 09:00")
    expect(describeCronExpression("0 9 * * 0,7")).toBe("weekly on Sunday at 09:00")
    // 2026-01-01 is a Thursday: the next Sunday is January 4, and a
    // Friday-to-Sunday range runs Friday, Saturday, then Sunday via 7.
    expect(nextCronRun("0 0 * * 7", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-04T00:00:00.000Z")
    expect(nextCronRun("0 0 * * 5-7", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-02T00:00:00.000Z")
    expect(nextCronRun("0 0 * * 5-7", "UTC", new Date("2026-01-03T00:00:00Z"))?.toISOString())
        .toBe("2026-01-04T00:00:00.000Z")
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

it("does not reject schedules that never occur in their timezone per browser data", () => {
    // October 1 is a Sunday only in years when it is the first Sunday of
    // October, which is exactly when Australia/Sydney springs forward
    // 02:00 -> 03:00, so 02:30 that day never occurs in that zone. That
    // judgement rests on timezone data, which can lag the server's: a
    // browser with older data can show no occurrence for a schedule the
    // server accepts, so validation must not block it. The calendar
    // occurrence exists, the preview warns advisedly, and the server
    // rejects it on save if it genuinely never occurs there.
    const expression = "30 2 */100 10 */7"
    expect(validateCronExpressionSyntax(expression)).toBeNull()
    expect(hasCronCalendarOccurrence(expression)).toBe(true)
    expect(validateCronExpression(expression)).toBeNull()
    expect(validateCronExpression(expression, "UTC")).toBeNull()
    expect(nextCronRun(expression, "Australia/Sydney")).toBeNull()
    expect(validateCronExpression(expression, "Australia/Sydney")).toBeNull()
    expect(validateCronExpression(expression, "australia/sydney")).toBeNull()
    expect(cronScheduleOccurrenceWarningMessage("Australia/Sydney")).toBe(
        "Your browser's timezone data shows no occurrence of this schedule in Australia/Sydney, so it may never run there. You can still save; the server confirms the schedule on save and rejects it if it never runs there.",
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
    // left to the server, not blocked by browser timezone data.
    const expression = "* 2 1-7 10 */7"
    expect(nextCronRun(expression, "Australia/Sydney", new Date("2026-01-01T00:00:00Z"))).toBeNull()
    expect(hasCronCalendarOccurrence(expression)).toBe(true)
    expect(validateCronExpression(expression, "Australia/Sydney")).toBeNull()
    expect(validateCronExpression(expression, "UTC")).toBeNull()
})

it("reuses a transition date's offset structure only when it still verifies", () => {
    // Moldova moved its spring-forward from 02:00 to 03:00 local between
    // 2021 and 2022, so 02:30 on the last Sunday of March is in the gap
    // in 2021 and occurs in 2022: the cached 2021 transition must not be
    // assumed to have stayed at the same time of day.
    expect(nextCronRun("30 2 25-31 3 */7", "Europe/Chisinau", new Date("2021-03-01T00:00:00Z"))?.toISOString())
        .toBe("2022-03-27T00:30:00.000Z")
    // New Brunswick moved its spring-forward the other way, from 02:00 in
    // 1992 to 00:01 in 1993, so the transition is already past where the
    // cached structure expects it; 02:30 occurs after the 1993 gap.
    expect(nextCronRun("30 2 1-7 4 */7", "America/Moncton", new Date("1992-03-01T00:00:00Z"))?.toISOString())
        .toBe("1993-04-04T05:30:00.000Z")
    // October 1 is Sydney's spring-forward Sunday in 2023 (02:30 in the
    // gap) and an ordinary Tuesday in 2024, when 02:30 occurs.
    expect(nextCronRun("30 2 1 10 *", "Australia/Sydney", new Date("2023-09-01T00:00:00Z"))?.toISOString())
        .toBe("2024-09-30T16:30:00.000Z")
    // The other transition: the first Sunday of October 2026 is in the
    // gap, and the first Sunday of April 2027 falls back, so 02:30 is
    // ambiguous and fires at its first instant (AEDT, UTC+11).
    expect(nextCronRun("30 2 1-7 4,10 */7", "Australia/Sydney", new Date("2026-09-01T00:00:00Z"))?.toISOString())
        .toBe("2027-04-03T15:30:00.000Z")
    // The Saturday before spring-forward is an ordinary date even though
    // the transition falls inside the sampled window around it.
    expect(nextCronRun("30 2 1-7 10 */6", "Australia/Sydney", new Date("2026-09-01T00:00:00Z"))?.toISOString())
        .toBe("2026-10-02T16:30:00.000Z")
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
        expect(nextCronRun(expression, "UTC"), expression).toBeNull()
    }
})

it("validates IANA timezones, treating empty as UTC and rejecting Local", () => {
    expect(canBrowserPreviewTimezone("UTC")).toBe(true)
    expect(cronSchedulePreviewUnavailableMessage("America/Coyhaique"))
        .toContain("does not know America/Coyhaique")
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
    // years out.
    expect(nextCronRun("0 0 29 2 *", "UTC", new Date("2096-03-01T00:00:00Z"))?.toISOString())
        .toBe("2104-02-29T00:00:00.000Z")
    // February 29 Sundays (*/7 is Sundays only, a star field, so AND):
    // 2032, 2060, 2088, then a forty-year gap to 2128. The preview must
    // find these instead of going blank beyond a short horizon.
    expect(nextCronRun("0 0 29 2 */7", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2032-02-29T00:00:00.000Z")
    expect(nextCronRun("0 0 29 2 */7", "UTC", new Date("2032-03-01T00:00:00Z"))?.toISOString())
        .toBe("2060-02-29T00:00:00.000Z")
    expect(nextCronRun("0 0 29 2 */7", "UTC", new Date("2088-03-01T00:00:00Z"))?.toISOString())
        .toBe("2128-02-29T00:00:00.000Z")
    // Plain SUN is restricted, so it ORs instead: February Sundays or
    // February 29, starting with Sunday 2026-02-01. Only the stepped
    // star field above ANDs to February 29 Sundays.
    expect(nextCronRun("0 0 29 2 SUN", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-02-01T00:00:00.000Z")
    // Months outside the set are skipped to the next allowed month,
    // adjacent or wrapping the year: February 30 never occurs, so this
    // lands on March 30, and a January-only schedule wraps to January.
    expect(nextCronRun("0 0 30 2,3 *", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-03-30T00:00:00.000Z")
    expect(nextCronRun("0 0 1 1 *", "UTC", new Date("2026-06-01T00:00:00Z"))?.toISOString())
        .toBe("2027-01-01T00:00:00.000Z")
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

it("applies the AND rule when either day field starts with a star, stepped or not", () => {
    // 2026-01-01 is a Thursday. Odd dates that are Mondays: January 5
    // and 19, then February 9 (not January 3, the first odd date, and not
    // January 12, an even Monday).
    expect(nextCronRun("0 0 */2 * MON", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-05T00:00:00.000Z")
    expect(nextCronRun("0 0 */2 * MON", "UTC", new Date("2026-01-05T00:00:00Z"))?.toISOString())
        .toBe("2026-01-19T00:00:00.000Z")
    expect(nextCronRun("0 0 */2 * MON", "UTC", new Date("2026-01-19T00:00:00Z"))?.toISOString())
        .toBe("2026-02-09T00:00:00.000Z")
    // The 1st of the month on a Sunday/Tuesday/Thursday/Saturday (*/2):
    // February 1 2026 is a Sunday; March 1 too, then August 1 (Saturday).
    expect(nextCronRun("0 0 1 * */2", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-02-01T00:00:00.000Z")
    expect(nextCronRun("0 0 1 * */2", "UTC", new Date("2026-03-01T00:00:00Z"))?.toISOString())
        .toBe("2026-08-01T00:00:00.000Z")
    // Both stepped stars AND: odd dates on Sunday/Wednesday/Saturday
    // (*/3) start January 3 (Saturday), 7 (Wednesday), 11 (Sunday).
    expect(nextCronRun("0 0 */2 * */3", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-03T00:00:00.000Z")
    expect(nextCronRun("0 0 */2 * */3", "UTC", new Date("2026-01-03T00:00:00Z"))?.toISOString())
        .toBe("2026-01-07T00:00:00.000Z")
    expect(nextCronRun("0 0 */2 * */3", "UTC", new Date("2026-01-07T00:00:00Z"))?.toISOString())
        .toBe("2026-01-11T00:00:00.000Z")
    // Only a leading star carries the bit: "15,*" is restricted, so with
    // Mondays it ORs to every day, while "*,15" ANDs to Mondays only.
    expect(parseCronExpression("0 0 15,* * MON")?.dayOfMonthStar).toBe(false)
    expect(parseCronExpression("0 0 *,15 * MON")?.dayOfMonthStar).toBe(true)
    expect(nextCronRun("0 0 15,* * MON", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-02T00:00:00.000Z")
    expect(nextCronRun("0 0 *,15 * MON", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2026-01-05T00:00:00.000Z")
    // February 1 (*/31 is the 1st only) on a Monday: 2027, then 2038.
    expect(nextCronRun("0 0 */31 2 MON", "UTC", new Date("2026-01-01T00:00:00Z"))?.toISOString())
        .toBe("2027-02-01T00:00:00.000Z")
    expect(nextCronRun("0 0 */31 2 MON", "UTC", new Date("2027-02-01T00:00:00Z"))?.toISOString())
        .toBe("2038-02-01T00:00:00.000Z")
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

it("skips spring-forward gaps and splits ambiguous fall-back times by star fields", () => {
    // Pacific/Apia skipped 2011-12-30 entirely. A December 30 schedule
    // is omitted that year, not shifted forward onto December 31, so
    // the next run is December 30, 2012 (2012-12-29T10:00Z at +14).
    // The server seam table pins the same case.
    expect(nextCronRun("0 0 30 12 *", "Pacific/Apia", new Date("2011-12-29T11:00:00Z"))?.toISOString())
        .toBe("2012-12-29T10:00:00.000Z")
    // 02:30 does not exist in New York on 2026-03-08.
    expect(nextCronRun("30 2 * * *", "America/New_York", new Date("2026-03-08T05:00:00Z"))?.toISOString())
        .toBe("2026-03-09T06:30:00.000Z")
    // 01:30 happens twice in New York on 2026-11-01 (EDT, then EST).
    // With both fields fixed it fires once, at the first instant: from
    // inside the first pass the next run is the following day, not the
    // second 01:30.
    expect(nextCronRun("30 1 * * *", "America/New_York", new Date("2026-11-01T05:15:00Z"))?.toISOString())
        .toBe("2026-11-01T05:30:00.000Z")
    expect(nextCronRun("30 1 * * *", "America/New_York", new Date("2026-11-01T05:45:00Z"))?.toISOString())
        .toBe("2026-11-02T06:30:00.000Z")
    // Anchored inside the second pass (01:15 EST), the second 01:30 still
    // never fires: the ambiguous time occurs at its first instant only.
    expect(nextCronRun("30 1 * * *", "America/New_York", new Date("2026-11-01T06:15:00Z"))?.toISOString())
        .toBe("2026-11-02T06:30:00.000Z")
    // A minute and hour star fires at both instants of every ambiguous
    // wall time: after 01:59 EDT comes 01:00 EST, and the second pass
    // runs minute by minute like the first.
    expect(nextCronRun("* * * * *", "America/New_York", new Date("2026-11-01T05:59:00Z"))?.toISOString())
        .toBe("2026-11-01T06:00:00.000Z")
    expect(nextCronRun("* * * * *", "America/New_York", new Date("2026-11-01T06:30:00Z"))?.toISOString())
        .toBe("2026-11-01T06:31:00.000Z")
    expect(nextCronRun("* * * * *", "America/New_York", new Date("2026-11-01T05:30:00Z"))?.toISOString())
        .toBe("2026-11-01T05:31:00.000Z")
    // A stepped minute star repeats too, including from inside the
    // first pass past the repeated wall time (01:57 EDT -> 01:00 EST).
    expect(nextCronRun("*/5 * * * *", "America/New_York", new Date("2026-11-01T05:57:00Z"))?.toISOString())
        .toBe("2026-11-01T06:00:00.000Z")
    expect(nextCronRun("*/5 * * * *", "America/New_York", new Date("2026-11-01T06:02:00Z"))?.toISOString())
        .toBe("2026-11-01T06:05:00.000Z")
    // An hour star with a fixed minute repeats as well: 01:00 fires in
    // both EDT and EST, as @hourly (which expands to it) does.
    expect(nextCronRun("0 * * * *", "America/New_York", new Date("2026-11-01T04:30:00Z"))?.toISOString())
        .toBe("2026-11-01T05:00:00.000Z")
    expect(nextCronRun("0 * * * *", "America/New_York", new Date("2026-11-01T05:30:00Z"))?.toISOString())
        .toBe("2026-11-01T06:00:00.000Z")
    expect(nextCronRun("@hourly", "America/New_York", new Date("2026-11-01T05:30:00Z"))?.toISOString())
        .toBe("2026-11-01T06:00:00.000Z")
    expect(nextCronRun("0 * * * *", "America/New_York", new Date("2026-11-01T06:30:00Z"))?.toISOString())
        .toBe("2026-11-01T07:00:00.000Z")
    // A minute star with a fixed hour repeats that hour's wall times.
    expect(nextCronRun("*/30 1 * * *", "America/New_York", new Date("2026-11-01T05:45:00Z"))?.toISOString())
        .toBe("2026-11-01T06:00:00.000Z")
    // The same value sets spelled as ranges with neither field a star
    // fire once: the repeated hour is skipped entirely, from either
    // pass, unlike the star spellings above.
    expect(nextCronRun("0 0-23 * * *", "America/New_York", new Date("2026-11-01T05:30:00Z"))?.toISOString())
        .toBe("2026-11-01T07:00:00.000Z")
    expect(nextCronRun("0-59 0-23 * * *", "America/New_York", new Date("2026-11-01T05:59:00Z"))?.toISOString())
        .toBe("2026-11-01T07:00:00.000Z")
    expect(nextCronRun("0-59 0-23 * * *", "America/New_York", new Date("2026-11-01T06:30:00Z"))?.toISOString())
        .toBe("2026-11-01T07:00:00.000Z")
    // One star on either field is enough to repeat, even when the
    // other field spells the full range.
    expect(nextCronRun("0-59 * * * *", "America/New_York", new Date("2026-11-01T05:59:00Z"))?.toISOString())
        .toBe("2026-11-01T06:00:00.000Z")
    expect(nextCronRun("* 0-23 * * *", "America/New_York", new Date("2026-11-01T05:59:00Z"))?.toISOString())
        .toBe("2026-11-01T06:00:00.000Z")
})

it("fires fixed ambiguous times once in half-hour and three-quarter-hour DST zones", () => {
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
    // A star schedule repeats the half-hour fold on Lord Howe too:
    // after 01:59 +11 comes 01:30 +10:30, not 02:00.
    expect(nextCronRun("* * * * *", "Australia/Lord_Howe", new Date("2026-04-04T14:59:00Z"))?.toISOString())
        .toBe("2026-04-04T15:00:00.000Z")
})

it("orders next runs across wall dates overlapping at a midnight-crossing fold", () => {
    // America/Goose_Bay fell back 2010-11-07 00:01 ADT (-03:00) to
    // 23:01 AST (-04:00) on November 6, so 23:01-23:59 on November 6
    // and 00:00 on November 7 repeat, and the two wall dates overlap
    // in instant order: Nov 7 00:00 first-fold (03:00Z) precedes
    // Nov 6 23:01 second-fold (03:01Z). The earliest instant across
    // both dates wins, so the every-minute cadence runs straight
    // through the fold. The server parser pins the same anchors and
    // expectations.
    // Nov 6 23:59-03:00, first pass; next is Nov 7 00:00-03:00,
    // first pass, not Nov 6 23:01-04:00, second pass.
    expect(nextCronRun("* * * * *", "America/Goose_Bay", new Date("2010-11-07T02:59:00Z"))?.toISOString())
        .toBe("2010-11-07T03:00:00.000Z")
    // Nov 7 00:00-03:00, first pass; next is Nov 6 23:01-04:00,
    // second pass, on the previous wall date.
    expect(nextCronRun("* * * * *", "America/Goose_Bay", new Date("2010-11-07T03:00:00Z"))?.toISOString())
        .toBe("2010-11-07T03:01:00.000Z")
    // Nov 6 23:59-04:00, second pass; next is Nov 7 00:00-04:00,
    // second pass.
    expect(nextCronRun("* * * * *", "America/Goose_Bay", new Date("2010-11-07T03:59:00Z"))?.toISOString())
        .toBe("2010-11-07T04:00:00.000Z")
})

it("validates and canonicalizes catalog zones Intl cannot resolve", async () => {
    // America/Coyhaique was added in tzdata 2025b; a browser on older
    // data throws for it in Intl. It is in the server-aligned catalog,
    // so validation, canonicalization and the picker must not consult
    // Intl: only preview capability does.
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
        // Preview is the only casualty, and it must say so rather than
        // claim the schedule never runs.
        expect(fresh.canBrowserPreviewTimezone("America/Coyhaique")).toBe(false)
        expect(fresh.canBrowserPreviewTimezone("Europe/London")).toBe(true)
        expect(fresh.nextCronRun("0 0 * * *", "America/Coyhaique")).toBeNull()
        expect(fresh.cronSchedulePreviewUnavailableMessage("America/Coyhaique"))
            .toContain("cannot preview this schedule")
        expect(fresh.cronSchedulePreviewUnavailableMessage("America/Coyhaique"))
            .toContain("You can still save")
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

it("formats next cron occurrences from the stored fields", () => {
    const from = new Date("2026-01-01T00:00:00Z")
    expect(formatNextCronOccurrence("0 9 * * *", "UTC", from)).toContain("09:00")
    expect(formatNextCronOccurrence("0 9 * * *", "America/New_York", from)).toContain("09:00")
    // A sparse schedule still previews its occurrence decades out.
    expect(formatNextCronOccurrence("0 0 29 2 */7", "UTC", new Date("2032-03-01T00:00:00Z")))
        .toContain("2060")
    // A schedule that never occurs has no next occurrence to format.
    expect(formatNextCronOccurrence("0 0 30 2 *", "UTC", from)).toBeNull()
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
        expect(formatNextCronOccurrence("0 9 * * *", "Europe/London", from))
            .toBe("2026-01-01T09:00:00.000Z")
    } finally {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
    }
})

it("explains the AND/OR day rule only when both day fields participate", () => {
    expect(cronDayRuleExplanation("0 0 */2 * MON")).toContain("AND")
    expect(cronDayRuleExplanation("0 0 1 * MON")).toContain("OR")
    expect(cronDayRuleExplanation("0 9 * * MON-FRI")).toBeNull()
    expect(cronDayRuleExplanation("not cron")).toBeNull()
})
