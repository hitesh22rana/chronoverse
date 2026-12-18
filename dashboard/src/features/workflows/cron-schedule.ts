/**
 * Client-side mirror of the server cron contract: a standard five-field
 * expression (minute hour day-of-month month day-of-week) or one of the
 * @yearly/@annually/@monthly/@weekly/@daily/@midnight/@hourly descriptors,
 * evaluated as wall-clock time in an IANA timezone. @every, TZ=/CRON_TZ=
 * prefixes and a seconds field are rejected, as are steps over 10000,
 * schedules with no calendar occurrence (e.g. February 30) and the
 * timezones "Local", "Factory" and "localtime". Whether a schedule with
 * a calendar occurrence ever occurs in its timezone depends on that
 * zone's transition rules, and the browser's timezone data can lag the
 * server's, so that judgement is the server's alone: the form warns but
 * does not block on it. Descriptors are exact-case. A day
 * field starting with "*" carries the Vixie star bit, stepped or not:
 * when either day field is a star field both must match, and only when
 * both are restricted does either matching suffice.
 */

// A Map, not a plain object: the lookup key is user input, and a plain
// object would resolve "constructor"/"toString"/"__proto__" through the
// prototype chain instead of missing.
const cronDescriptors = new Map<string, string>([
    ["@yearly", "0 0 1 1 *"],
    ["@annually", "0 0 1 1 *"],
    ["@monthly", "0 0 1 * *"],
    ["@weekly", "0 0 * * 0"],
    ["@daily", "0 0 * * *"],
    ["@midnight", "0 0 * * *"],
    ["@hourly", "0 * * * *"],
])

export type CronPreset = "every-minute" | "hourly" | "daily" | "weekly" | "monthly" | "custom"

export const cronPresets: { value: CronPreset; label: string; expression: string | null }[] = [
    { value: "every-minute", label: "Every minute", expression: "* * * * *" },
    { value: "hourly", label: "Hourly", expression: "0 * * * *" },
    { value: "daily", label: "Daily", expression: "0 0 * * *" },
    { value: "weekly", label: "Weekly", expression: "0 0 * * 0" },
    { value: "monthly", label: "Monthly", expression: "0 0 1 * *" },
    { value: "custom", label: "Custom", expression: null },
]

const monthNames = ["JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC"]
const weekdayNames = ["SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"]

type FieldSpec = {
    label: string
    min: number
    max: number
    names?: string[]
}

const fieldSpecs: FieldSpec[] = [
    { label: "minute", min: 0, max: 59 },
    { label: "hour", min: 0, max: 23 },
    { label: "day of month", min: 1, max: 31 },
    { label: "month", min: 1, max: 12, names: monthNames },
    { label: "day of week", min: 0, max: 6, names: weekdayNames },
]

export type ParsedCron = {
    /** Canonical five-field form; descriptors are expanded. */
    expression: string
    minutes: number[]
    hours: number[]
    daysOfMonth: number[]
    months: number[]
    daysOfWeek: number[]
    /** The field starts with "*", so the day rule is AND, not OR. */
    dayOfMonthStar: boolean
    dayOfWeekStar: boolean
}

function isFullRange(values: number[], spec: FieldSpec): boolean {
    return values.length === spec.max - spec.min + 1
}

/**
 * Whether the day rule matches every date: under AND (either field a star
 * field) both sets must cover every day, while under OR (both restricted)
 * either full-cover set (e.g. day-of-month 1-31) already matches daily.
 */
function matchesEveryDay(parsed: ParsedCron): boolean {
    const dayOfMonthFull = isFullRange(parsed.daysOfMonth, fieldSpecs[2])
    const dayOfWeekFull = isFullRange(parsed.daysOfWeek, fieldSpecs[4])
    return parsed.dayOfMonthStar || parsed.dayOfWeekStar
        ? dayOfMonthFull && dayOfWeekFull
        : dayOfMonthFull || dayOfWeekFull
}

/**
 * The Vixie day rule: when both day fields are restricted (neither starts
 * with "*") a day matches if either field does; when either is a star
 * field, stepped or not, both must match.
 */
function cronDayMatches(parsed: ParsedCron, dayOfMonthMatch: boolean, dayOfWeekMatch: boolean): boolean {
    return parsed.dayOfMonthStar || parsed.dayOfWeekStar
        ? dayOfMonthMatch && dayOfWeekMatch
        : dayOfMonthMatch || dayOfWeekMatch
}

/** Expands a descriptor and collapses whitespace; other input is returned trimmed. */
export function normalizeCronExpression(expression: string): string {
    const trimmed = expression.trim()
    return cronDescriptors.get(trimmed) ?? trimmed.split(/\s+/).filter(Boolean).join(" ")
}

function parseFieldValue(token: string, spec: FieldSpec): number | null {
    if (/^\d+$/.test(token)) {
        const value = Number(token)
        return value >= spec.min && value <= spec.max ? value : null
    }
    if (spec.names && /^[A-Za-z]+$/.test(token)) {
        // ASCII-only folding, matching the server: Unicode uppercase would
        // also fold "ſun" to SUN and "frı" to FRI, which the server rejects.
        const index = spec.names.indexOf(token.toUpperCase())
        if (index !== -1) return spec.min + index
    }
    return null
}

function parseField(field: string, spec: FieldSpec): number[] | null {
    const values = new Set<number>()
    for (const item of field.split(",")) {
        if (!item) return null
        const [rangePart, stepPart, ...extra] = item.split("/")
        if (extra.length > 0 || rangePart === "") return null

        let step = 1
        if (stepPart !== undefined) {
            if (!/^\d+$/.test(stepPart)) return null
            step = Number(stepPart)
            if (step < 1 || step > 10000) return null
        }

        let low: number
        let high: number
        if (rangePart === "*") {
            low = spec.min
            high = spec.max
        } else if (rangePart.includes("-")) {
            const [lowToken, highToken, ...rest] = rangePart.split("-")
            if (rest.length > 0 || !lowToken || !highToken) return null
            const parsedLow = parseFieldValue(lowToken, spec)
            const parsedHigh = parseFieldValue(highToken, spec)
            if (parsedLow === null || parsedHigh === null || parsedLow > parsedHigh) return null
            low = parsedLow
            high = parsedHigh
        } else {
            const value = parseFieldValue(rangePart, spec)
            if (value === null) return null
            low = value
            // "2/3" means every 3 starting at 2, as in standard cron parsers.
            high = stepPart === undefined ? value : spec.max
        }

        for (let value = low; value <= high; value += step) values.add(value)
    }
    // Every accepted item adds at least its low value, so this is never empty.
    return [...values].sort((a, b) => a - b)
}

/**
 * A day field carries the cron star bit when it starts with "*", stepped
 * or not (a stepped star counts, "15,*" does not). That decides the
 * day-of-month/day-of-week AND/OR rule, matching the server parser.
 */
function isStarField(field: string): boolean {
    return field.startsWith("*")
}

/** Parses an expression, or returns null when the server would reject it. */
export function parseCronExpression(expression: string): ParsedCron | null {
    const trimmed = expression.trim()
    if (!trimmed || trimmed.startsWith("@") && !cronDescriptors.has(trimmed)) return null
    if (/^(TZ|CRON_TZ)=/i.test(trimmed)) return null

    const normalized = normalizeCronExpression(trimmed)
    const fields = normalized.split(" ")
    if (fields.length !== 5) return null

    const parsed = fields.map((field, index) => parseField(field, fieldSpecs[index]))
    if (parsed.some((values) => values === null)) return null
    const [minutes, hours, daysOfMonth, months, daysOfWeek] = parsed as number[][]

    return {
        expression: normalized,
        minutes,
        hours,
        daysOfMonth,
        months,
        daysOfWeek,
        dayOfMonthStar: isStarField(fields[2]),
        dayOfWeekStar: isStarField(fields[4]),
    }
}

/**
 * The preset an expression is equivalent to, comparing expanded value
 * sets and the day rule rather than spelling: full-cover sets such as
 * day-of-month 1-31 or day-of-week 0-6 count the same as "*", subject to
 * the AND/OR rule (so "0 0 1-31 * 0" is daily under OR, while
 * the same day-of-month with a stepped Sunday field is weekly under AND).
 */
export function presetForCronExpression(expression: string): CronPreset {
    const parsed = parseCronExpression(expression)
    if (!parsed) return "custom"
    const [minuteSpec, hourSpec, dayOfMonthSpec, monthSpec, dayOfWeekSpec] = fieldSpecs
    if (!isFullRange(parsed.months, monthSpec)) return "custom"
    const everyDay = matchesEveryDay(parsed)
    if (everyDay && isFullRange(parsed.minutes, minuteSpec) && isFullRange(parsed.hours, hourSpec)) {
        return "every-minute"
    }
    if (everyDay && parsed.minutes.join(",") === "0" && isFullRange(parsed.hours, hourSpec)) {
        return "hourly"
    }
    if (parsed.minutes.join(",") !== "0" || parsed.hours.join(",") !== "0") return "custom"
    if (everyDay) return "daily"
    const andRule = parsed.dayOfMonthStar || parsed.dayOfWeekStar
    if (andRule && isFullRange(parsed.daysOfMonth, dayOfMonthSpec) && parsed.daysOfWeek.join(",") === "0") {
        return "weekly"
    }
    if (andRule && isFullRange(parsed.daysOfWeek, dayOfWeekSpec) && parsed.daysOfMonth.join(",") === "1") {
        return "monthly"
    }
    return "custom"
}

const cronHelp = "Use five fields (minute hour day-of-month month day-of-week) or a descriptor such as @daily."

/**
 * Returns a user-facing syntax error, or null when the expression parses.
 * Occurrence is not checked here: calendar occurrence is timezone-independent
 * and in-zone occurrence depends on the timezone (see validateCronExpression).
 */
export function validateCronExpressionSyntax(expression: string): string | null {
    const trimmed = expression.trim()
    if (!trimmed) return "Cron expression is required"
    if (trimmed.split(/\s+/).join(" ").length > 256) return "Cron expression must be at most 256 characters"
    if (/^(TZ|CRON_TZ)=/i.test(trimmed)) {
        return "Set the timezone in the timezone field instead of a TZ= prefix"
    }
    if (trimmed.startsWith("@every")) return "@every is not supported; use a five-field cron expression"
    if (trimmed.startsWith("@") && !cronDescriptors.has(trimmed)) {
        return `Unknown descriptor. ${cronHelp}`
    }
    const fields = normalizeCronExpression(trimmed).split(" ").filter(Boolean)
    if (fields.length === 6) return "Seconds are not supported; use five fields without a seconds field"
    if (fields.length !== 5) return `Cron expression must have five fields. ${cronHelp}`
    for (let index = 0; index < fields.length; index++) {
        if (parseField(fields[index], fieldSpecs[index]) === null) {
            const spec = fieldSpecs[index]
            const names = spec.names ? ` or ${spec.names[0]}-${spec.names[spec.names.length - 1]}` : ""
            return `Invalid ${spec.label} field "${fields[index]}" (allowed ${spec.min}-${spec.max}${names}, with lists, ranges and steps)`
        }
    }
    return null
}

/**
 * The definitive message for a schedule with no calendar occurrence: it
 * never runs in any timezone, whatever the timezone data says.
 */
export function cronScheduleNeverOccursMessage(timezone: string): string {
    return `This schedule never runs in ${timezone}. Check the day-of-month, month and time fields`
}

/**
 * The advisory message for a schedule the browser's timezone data shows
 * no occurrence of in its timezone (every occurrence inside a
 * spring-forward gap, as far as that data knows). Not definitive: the
 * server's timezone data can be newer and show an occurrence the browser
 * misses, so saving stays allowed and the server decides.
 */
export function cronScheduleOccurrenceWarningMessage(timezone: string): string {
    return `Your browser's timezone data shows no occurrence of this schedule in ${timezone}, so it may never run there. You can still save; the server confirms the schedule on save and rejects it if it never runs there.`
}

/**
 * Whether some calendar date matches the schedule's month and day rule,
 * ignoring timezone transitions. This is the timezone-independent half
 * of occurrence: February 30 and April 31 under the AND rule match no
 * date and can never occur anywhere, while the OR rule rescues e.g.
 * "0 0 31 4 1" (Mondays in April). A schedule with a matching date can
 * still never occur in a particular timezone when every occurrence
 * falls in a spring-forward gap there, but that depends on the zone's
 * transition rules, which the browser's timezone data may not have
 * caught up with. Under the OR rule (both day fields restricted) a
 * weekday match alone suffices, and every month contains every weekday,
 * so a calendar occurrence always exists. Under the AND rule the
 * candidate dates (allowed month, allowed day-of-month that exists in
 * it) are checked over a full 400-year Gregorian cycle, after which
 * dates and weekdays repeat exactly, so no real schedule misses for
 * sparsity: the longest gap is the forty years between February 29
 * Sundays. Returns false for an expression that does not parse.
 */
export function hasCronCalendarOccurrence(expression: string): boolean {
    const parsed = parseCronExpression(expression)
    if (!parsed) return false
    if (!parsed.dayOfMonthStar && !parsed.dayOfWeekStar) return true
    const daysOfWeek = new Set(parsed.daysOfWeek)
    for (let year = 2000; year < 2400; year++) {
        for (const month of parsed.months) {
            const daysInMonth = new Date(Date.UTC(year, month, 0)).getUTCDate()
            for (const day of parsed.daysOfMonth) {
                if (day > daysInMonth) continue
                if (daysOfWeek.has(new Date(Date.UTC(year, month - 1, day)).getUTCDay())) return true
            }
        }
    }
    return false
}

/**
 * Returns a user-facing validation error, or null when the expression
 * may be submitted for `timezone` (empty means UTC; any-case names are
 * canonicalized). Only timezone-independent failures block: syntax, an
 * invalid timezone, and a schedule with no calendar occurrence. A
 * schedule whose every occurrence falls in a spring-forward gap in its
 * timezone (e.g. 02:30 on the first Sunday of October in
 * Australia/Sydney, which is when that zone springs forward) is not
 * rejected here, because the browser's timezone data can lag the
 * server's and show no occurrence for a schedule the server accepts;
 * the server is authoritative on save and rejects a schedule that
 * genuinely never occurs in its timezone.
 */
export function validateCronExpression(expression: string, timezone = "UTC"): string | null {
    const syntaxError = validateCronExpressionSyntax(expression)
    if (syntaxError) return syntaxError
    const timezoneError = validateTimezone(timezone)
    if (timezoneError) return timezoneError
    if (!hasCronCalendarOccurrence(expression.trim())) {
        return cronScheduleNeverOccursMessage(canonicalizeTimezone(timezone))
    }
    return null
}

const timezoneValidity = new Map<string, boolean>()

/** Empty means UTC, matching the server. */
export function isValidTimezone(timezone: string): boolean {
    const trimmed = timezone.trim()
    if (!trimmed) return true
    const cached = timezoneValidity.get(trimmed)
    if (cached !== undefined) return cached
    let valid: boolean
    if (/^(local|factory|localtime)$/i.test(trimmed) || /^[+-]/.test(trimmed)) {
        // "Local", "Factory" and "localtime" are rejected by the server, and
        // fixed offsets are not IANA names even though Intl would accept
        // "+05:30".
        valid = false
    } else {
        try {
            new Intl.DateTimeFormat("en-US", { timeZone: trimmed })
            valid = true
        } catch {
            valid = false
        }
    }
    timezoneValidity.set(trimmed, valid)
    return valid
}

export function validateTimezone(timezone: string): string | null {
    if (timezone.trim().length > 64) return "Timezone must be at most 64 characters"
    return isValidTimezone(timezone)
        ? null
        : "Enter a valid IANA timezone (e.g. America/New_York, Europe/London or UTC)"
}

/** The browser's IANA timezone, falling back to UTC. */
export function browserTimezone(): string {
    try {
        return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC"
    } catch {
        return "UTC"
    }
}

/**
 * ICU's supported list still uses the pre-rename name for these zones,
 * while the server stores the modern IANA name (the value on the right).
 * Without this mapping a stored Asia/Kolkata would sit in the dropdown
 * next to ICU's Asia/Calcutta as a duplicate entry for the same zone, and
 * canonicalizing it through Intl would rename it back to Asia/Calcutta.
 */
const icuTimezoneAliases: Record<string, string> = {
    "Africa/Asmera": "Africa/Asmara",
    "America/Buenos_Aires": "America/Argentina/Buenos_Aires",
    "America/Catamarca": "America/Argentina/Catamarca",
    "America/Coral_Harbour": "America/Atikokan",
    "America/Cordoba": "America/Argentina/Cordoba",
    "America/Godthab": "America/Nuuk",
    "America/Indianapolis": "America/Indiana/Indianapolis",
    "America/Jujuy": "America/Argentina/Jujuy",
    "America/Louisville": "America/Kentucky/Louisville",
    "America/Mendoza": "America/Argentina/Mendoza",
    "Asia/Calcutta": "Asia/Kolkata",
    "Asia/Katmandu": "Asia/Kathmandu",
    "Asia/Rangoon": "Asia/Yangon",
    "Asia/Saigon": "Asia/Ho_Chi_Minh",
    "Atlantic/Faeroe": "Atlantic/Faroe",
    "Europe/Kiev": "Europe/Kyiv",
    "Pacific/Enderbury": "Pacific/Kanton",
    "Pacific/Ponape": "Pacific/Pohnpei",
    "Pacific/Truk": "Pacific/Chuuk",
}

/** Server-stored name -> the ICU alias above that denotes the same zone. */
const icuAliasByStoredTimezone = new Map(
    Object.entries(icuTimezoneAliases).map(([icuAlias, stored]) => [stored, icuAlias]),
)

/**
 * Stored names the supported list omits, keyed by lowercase: the modern
 * names above, plus the abbreviation zones Intl resolves to a different
 * zone entirely (CET -> Europe/Brussels), which the server stores as-is.
 * These are preserved exactly, and any-case input folds to them.
 */
const storedTimezonesByLowerCase = new Map(
    [...Object.values(icuTimezoneAliases), "CET", "EET", "EST", "HST", "MET", "MST", "WET"]
        .map((zone) => [zone.toLowerCase(), zone]),
)

let cachedTimezoneOptions: string[] | null | undefined

/** Selectable timezone names, always including UTC and the current value. */
export function timezoneOptions(current?: string): string[] | null {
    if (cachedTimezoneOptions === undefined) {
        const supported = (Intl as { supportedValuesOf?: (_key: string) => string[] }).supportedValuesOf
        if (typeof supported !== "function") {
            cachedTimezoneOptions = null
        } else {
            try {
                cachedTimezoneOptions = [...new Set(["UTC", ...supported("timeZone")])]
                    .sort((a, b) => a.localeCompare(b))
            } catch {
                cachedTimezoneOptions = null
            }
        }
    }
    if (!cachedTimezoneOptions) return null
    const trimmed = current?.trim()
    if (!trimmed) return cachedTimezoneOptions
    const canonical = canonicalizeTimezone(trimmed)
    // A stored modern name replaces its ICU alias counterpart instead of
    // appearing next to it as a second entry for the same zone.
    const counterpart = icuAliasByStoredTimezone.get(canonical)
    const options = counterpart
        ? cachedTimezoneOptions.filter((zone) => zone !== counterpart)
        : cachedTimezoneOptions
    if (options.includes(canonical)) return options
    // A stored name the supported list omits (e.g. Asia/Kolkata) still has
    // to be selectable so the current value can be shown and kept.
    return [...options, canonical].sort((a, b) => a.localeCompare(b))
}

let canonicalTimezonesByLowerCase: Map<string, string> | null | undefined

/** Formatters for Intl-canonicalized aliases (e.g. "us/eastern"), by lowercase input. */
const canonicalFormattersByAlias = new Map<string, Intl.DateTimeFormat>()

/**
 * Canonical-case timezone name for submission: the form accepts any case
 * (Intl does), but the server only accepts exact-case names, so the value
 * sent must be canonicalized, e.g. "america/new_york" becomes
 * "America/New_York" and "utc" becomes "UTC". Empty means UTC. Names the
 * supported list omits fall back to Intl's own canonicalization, which
 * resolves aliases the server also accepts ("us/eastern" ->
 * "America/New_York", "zulu"/"etc/utc"/"gmt" -> "UTC"), except stored
 * names such as Asia/Kolkata, which are preserved rather than renamed to
 * ICU's Asia/Calcutta. Unrecognized names are returned as typed;
 * validation rejects them.
 */
export function canonicalizeTimezone(timezone: string): string {
    const trimmed = timezone.trim()
    if (!trimmed) return "UTC"
    if (canonicalTimezonesByLowerCase === undefined) {
        const zones = timezoneOptions()
        canonicalTimezonesByLowerCase = zones
            ? new Map(zones.map((zone) => [zone.toLowerCase(), zone]))
            : null
    }
    const lowerCase = trimmed.toLowerCase()
    const match = canonicalTimezonesByLowerCase?.get(lowerCase)
        ?? storedTimezonesByLowerCase.get(lowerCase)
    if (match) return match
    let formatter = canonicalFormattersByAlias.get(lowerCase)
    if (!formatter) {
        try {
            formatter = new Intl.DateTimeFormat("en-US", { timeZone: trimmed })
        } catch {
            return trimmed
        }
        canonicalFormattersByAlias.set(lowerCase, formatter)
    }
    return formatter.resolvedOptions().timeZone || trimmed
}

const monthLabels = [
    "January", "February", "March", "April", "May", "June",
    "July", "August", "September", "October", "November", "December",
]
const weekdayLabels = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"]

const pad = (value: number) => String(value).padStart(2, "0")
// Only a step that wraps exactly (last + step lands on max + 1, e.g. */15
// minutes) is "every N": */7 minutes fires at :56 then :00, a four-minute
// gap, and 0,25,50 / 0,59 are not uniform across the hour either.
const isStepFrom = (values: number[], spec: FieldSpec) =>
    values.length > 1 && values[0] === spec.min &&
    values.every((value, index) => index === 0 || value - values[index - 1] === values[1] - values[0]) &&
    values[values.length - 1] + (values[1] - values[0]) === spec.max + 1

/** A short human-readable summary; falls back to quoting the expression. */
export function describeCronExpression(expression: string): string {
    const parsed = parseCronExpression(expression)
    if (!parsed) return `on cron schedule "${expression.trim()}"`
    const { minutes, hours, months } = parsed
    const [minuteSpec, hourSpec, , monthSpec] = fieldSpecs
    const everyMinute = isFullRange(minutes, minuteSpec)
    const everyHour = isFullRange(hours, hourSpec)
    const everyDay = matchesEveryDay(parsed)
    const everyMonth = isFullRange(months, monthSpec)
    const fixedTime = minutes.length === 1 && hours.length === 1
        ? `${pad(hours[0])}:${pad(minutes[0])}`
        : null

    if (everyMinute && everyHour && everyDay && everyMonth) return "every minute"
    if (isStepFrom(minutes, minuteSpec) && everyHour && everyDay && everyMonth) {
        return `every ${minutes[1] - minutes[0]} minutes`
    }
    if (minutes.length === 1 && everyHour && everyDay && everyMonth) {
        return minutes[0] === 0 ? "every hour" : `hourly at minute ${minutes[0]}`
    }
    const fixedTimeDescription = describeFixedTimeSchedule(parsed, fixedTime, everyDay, everyMonth)
    if (fixedTimeDescription) return fixedTimeDescription
    return `on cron schedule "${expression.trim()}"`
}

/** The named cadences a single daily time can have, or null for the rest. */
function describeFixedTimeSchedule(
    parsed: ParsedCron,
    fixedTime: string | null,
    everyDay: boolean,
    everyMonth: boolean,
): string | null {
    const { daysOfMonth, months, daysOfWeek } = parsed
    // A named cadence needs the other day field to cover every day under
    // the AND rule: a stepped star field ("*/2") is a star field but only
    // matches some days, and a full-cover restricted field under OR
    // matches every day instead of narrowing to the named cadence.
    const andRule = parsed.dayOfMonthStar || parsed.dayOfWeekStar
    const dayOfMonthFull = isFullRange(daysOfMonth, fieldSpecs[2])
    const dayOfWeekFull = isFullRange(daysOfWeek, fieldSpecs[4])
    if (fixedTime && everyMonth) {
        if (everyDay) return `daily at ${fixedTime}`
        if (andRule && dayOfMonthFull && daysOfWeek.length === 1) {
            return `weekly on ${weekdayLabels[daysOfWeek[0]]} at ${fixedTime}`
        }
        if (andRule && dayOfMonthFull && daysOfWeek.join(",") === "1,2,3,4,5") {
            return `weekdays at ${fixedTime}`
        }
        if (andRule && dayOfMonthFull && daysOfWeek.join(",") === "0,6") {
            return `weekends at ${fixedTime}`
        }
        if (andRule && dayOfWeekFull && daysOfMonth.length === 1) {
            // Days 29-31 do not occur every month, so they do not get a
            // monthly cadence label either.
            return daysOfMonth[0] <= 28
                ? `monthly on day ${daysOfMonth[0]} at ${fixedTime}`
                : `on day ${daysOfMonth[0]} of each month that has one at ${fixedTime}`
        }
    }
    // February counts 29: a leap-day schedule does occur, while April 31
    // and February 30 never do and stay quoted instead of being labelled
    // with a cadence they do not have. February 29 itself is not yearly.
    const monthLengths = [31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31]
    if (fixedTime && months.length === 1 && daysOfMonth.length === 1 && andRule && dayOfWeekFull
        && daysOfMonth[0] <= monthLengths[months[0] - 1]) {
        return months[0] === 2 && daysOfMonth[0] === 29
            ? `on February 29 in leap years at ${fixedTime}`
            : `yearly on ${monthLabels[months[0] - 1]} ${daysOfMonth[0]} at ${fixedTime}`
    }
    return null
}

type WallTime = { year: number; month: number; day: number; hour: number; minute: number }

const formatters = new Map<string, Intl.DateTimeFormat>()

function wallFormatter(timezone: string): Intl.DateTimeFormat {
    let formatter = formatters.get(timezone)
    if (!formatter) {
        formatter = new Intl.DateTimeFormat("en-US", {
            timeZone: timezone,
            hourCycle: "h23",
            year: "numeric",
            month: "2-digit",
            day: "2-digit",
            hour: "2-digit",
            minute: "2-digit",
            second: "2-digit",
        })
        formatters.set(timezone, formatter)
    }
    return formatter
}

function wallTimeAt(instantMs: number, formatter: Intl.DateTimeFormat): WallTime & { second: number } {
    // Assigned field by field rather than through a parts object: offset
    // probes are the hot path of a long occurrence search, and this runs
    // several times per matching date. Literal parts carry no field.
    let year = 0
    let month = 0
    let day = 0
    let hour = 0
    let minute = 0
    let second = 0
    for (const part of formatter.formatToParts(new Date(instantMs))) {
        if (part.type === "year") year = Number(part.value)
        else if (part.type === "month") month = Number(part.value)
        else if (part.type === "day") day = Number(part.value)
        // Some engines report midnight as hour 24 even with hourCycle h23.
        else if (part.type === "hour") hour = Number(part.value) % 24
        else if (part.type === "minute") minute = Number(part.value)
        else if (part.type === "second") second = Number(part.value)
    }
    return { year, month, day, hour, minute, second }
}

const wallAsUtcMs = (wall: WallTime) => Date.UTC(wall.year, wall.month - 1, wall.day, wall.hour, wall.minute)

function offsetAt(instantMs: number, formatter: Intl.DateTimeFormat): number {
    const sampled = wallTimeAt(instantMs, formatter)
    return wallAsUtcMs(sampled) + sampled.second * 1000 - instantMs
}

type DayTransition = { atMs: number; offsetBefore: number; offset: number }
type DayOffsetSegments = { initialOffset: number; transitions: DayTransition[] }

/** A transition date's segments relative to its midnight, for reuse. */
type CachedDayOffsetSegments = {
    sampleKey: string
    initialOffset: number
    transitions: { atOffsetMs: number; offsetBefore: number; offset: number }[]
}

/**
 * The transition inside (startMs, endMs], where the sampled offsets at the
 * ends differ, found by binary search to the second: the first instant
 * whose offset is no longer startOffset. One transition per sample
 * interval is assumed, as the sampled fixed-day check already assumed (a
 * pair of transitions inside one interval, returning to the sampled
 * offset, would look like no transition at all); the closest tzdata
 * transitions are days apart, never twice inside one 28-hour interval.
 */
function findDayTransition(
    startMs: number,
    startOffset: number,
    endMs: number,
    endOffset: number,
    formatter: Intl.DateTimeFormat,
): DayTransition {
    let loSec = startMs / 1000
    let hiSec = endMs / 1000
    while (hiSec - loSec > 1) {
        const midSec = Math.floor((loSec + hiSec) / 2)
        if (offsetAt(midSec * 1000, formatter) === startOffset) loSec = midSec
        else hiSec = midSec
    }
    return { atMs: hiSec * 1000, offsetBefore: startOffset, offset: endOffset }
}

/**
 * Offset segments covering a local date, from samples 16 hours before to
 * 40 hours after its midnight-as-UTC, a window covering every instant
 * that date's wall times can map to. Resolving candidates from segments
 * is arithmetic, so a transition date costs one binary search instead of
 * formatting every candidate: an all-gap schedule such as every minute
 * of 02:00 on the first Sunday of October in Australia/Sydney matches
 * every year of the 400-year search, and formatting each of its 60 gap
 * minutes in each of those years blocked the form for seconds.
 *
 * The previous matching date's segments are reused only when they verify
 * against this date: the sampled offsets must match and each cached
 * transition must still fall at the same offset from midnight, checked
 * the second before it and at it. That is the common case for a schedule
 * pinned to a transition date, whose structure repeats yearly. A date
 * where the structure moved (a rule change, the other DST transition, an
 * ordinary date) fails verification and is sampled afresh, so a moved
 * transition is never assumed to have stayed put.
 */
function dayOffsetSegments(
    dayStartMs: number,
    formatter: Intl.DateTimeFormat,
    cached: CachedDayOffsetSegments | null,
): { segments: DayOffsetSegments; cached: CachedDayOffsetSegments | null } {
    const sampleTimes = [
        dayStartMs - 16 * 3_600_000,
        dayStartMs + 12 * 3_600_000,
        dayStartMs + 40 * 3_600_000,
    ]
    const sampleOffsets = sampleTimes.map((sample) => offsetAt(sample, formatter))
    if (cached && sampleOffsets.join(",") === cached.sampleKey && cached.transitions.every((transition) =>
        offsetAt(dayStartMs + transition.atOffsetMs - 1000, formatter) === transition.offsetBefore
        && offsetAt(dayStartMs + transition.atOffsetMs, formatter) === transition.offset)) {
        return {
            segments: {
                initialOffset: cached.initialOffset,
                transitions: cached.transitions.map((transition) => ({
                    atMs: dayStartMs + transition.atOffsetMs,
                    offsetBefore: transition.offsetBefore,
                    offset: transition.offset,
                })),
            },
            cached,
        }
    }
    const transitions: DayTransition[] = []
    for (let index = 0; index < 2; index++) {
        if (sampleOffsets[index] !== sampleOffsets[index + 1]) {
            transitions.push(findDayTransition(
                sampleTimes[index], sampleOffsets[index],
                sampleTimes[index + 1], sampleOffsets[index + 1], formatter,
            ))
        }
    }
    const segments = { initialOffset: sampleOffsets[0], transitions }
    if (transitions.length === 0) return { segments, cached }
    return {
        segments,
        cached: {
            sampleKey: sampleOffsets.join(","),
            initialOffset: sampleOffsets[0],
            transitions: transitions.map((transition) => ({
                atOffsetMs: transition.atMs - dayStartMs,
                offsetBefore: transition.offsetBefore,
                offset: transition.offset,
            })),
        },
    }
}

/**
 * The first instant whose wall-clock time equals wallMs (a wall time read
 * as UTC), or undefined inside a spring-forward gap. An ambiguous
 * fall-back wall time resolves to its first instant: it falls before the
 * transition's end-of-fold wall time, so the pre-transition offset
 * applies to it.
 */
function instantForWallTime(wallMs: number, segments: DayOffsetSegments): number | undefined {
    let offset = segments.initialOffset
    for (const transition of segments.transitions) {
        if (wallMs < transition.atMs + transition.offsetBefore) return wallMs - transition.offsetBefore
        if (wallMs < transition.atMs + transition.offset) return undefined
        offset = transition.offset
    }
    return wallMs - offset
}

/**
 * The next occurrence strictly after `from`, evaluated as wall-clock time in
 * `timezone` (empty means UTC). Nonexistent local times in a spring-forward
 * gap are skipped; an ambiguous fall-back time occurs once, at its first
 * instant only, even when `from` is anchored inside the second pass through
 * the repeated wall time, mirroring the server. Returns null for an invalid
 * expression/timezone or when nothing matches within a full 400-year
 * Gregorian cycle (146097 days, after which dates and weekdays repeat
 * exactly), so only truly impossible schedules such as February 31 miss:
 * the sparsest real gap, February 29 Sundays under the star AND rule,
 * is forty years. Months outside the month set are
 * skipped wholesale, so even an impossible February-only schedule scans
 * only its February days across the cycle.
 */
export function nextCronRun(expression: string, timezone: string, from: Date = new Date()): Date | null {
    const parsed = parseCronExpression(expression)
    const zone = timezone.trim() || "UTC"
    if (!parsed || !isValidTimezone(zone)) return null

    const formatter = wallFormatter(zone)
    const months = new Set(parsed.months)
    const daysOfMonth = new Set(parsed.daysOfMonth)
    const daysOfWeek = new Set(parsed.daysOfWeek)
    const fromMs = from.getTime()
    const start = wallTimeAt(fromMs, formatter)
    const fromWallMs = wallAsUtcMs(start)

    const startDayMs = Date.UTC(start.year, start.month - 1, start.day)
    let cachedSegments: CachedDayOffsetSegments | null = null
    for (let dayOffset = 0; dayOffset <= 146097;) {
        const date = new Date(startDayMs + dayOffset * 86_400_000)
        const year = date.getUTCFullYear()
        const month = date.getUTCMonth() + 1
        const day = date.getUTCDate()
        if (!months.has(month)) {
            // Jump to the first of the next allowed month, wrapping the
            // year, so a February-only schedule scans only Februarys.
            let jumpMonths = 1
            while (!months.has((month - 1 + jumpMonths) % 12 + 1)) jumpMonths++
            dayOffset += Math.round((Date.UTC(year, month - 1 + jumpMonths, 1) - date.getTime()) / 86_400_000)
            continue
        }
        dayOffset++

        if (!cronDayMatches(parsed, daysOfMonth.has(day), daysOfWeek.has(date.getUTCDay()))) continue

        const dayStartMs = date.getTime()
        const daySegments = dayOffsetSegments(dayStartMs, formatter, cachedSegments)
        cachedSegments = daySegments.cached
        let best: number | null = null
        let bestWallMs = 0
        for (const hour of parsed.hours) {
            for (const minute of parsed.minutes) {
                const wallMs = dayStartMs + (hour * 60 + minute) * 60_000
                // Ambiguous fall-back times fire once: a candidate whose
                // wall-clock time is not after the reference wall-clock time
                // is the second pass through the repeated hour.
                if (wallMs <= fromWallMs) continue
                // Later wall times can only beat the current best inside the
                // same DST-repeat window; beyond it instants are monotonic.
                if (best !== null && wallMs > bestWallMs + 3 * 3_600_000) break
                // Only the first instant of an ambiguous wall time ever
                // fires. Resolving to the earliest instant (rather than
                // the first one after `from`) is what keeps a reference
                // anchored in the second fold from returning that second
                // instant.
                const instant = instantForWallTime(wallMs, daySegments.segments)
                if (instant !== undefined && instant > fromMs && (best === null || instant < best)) {
                    best = instant
                    bestWallMs = wallMs
                }
            }
            if (best !== null && dayStartMs + hour * 3_600_000 > bestWallMs + 3 * 3_600_000) break
        }
        if (best !== null) return new Date(best)
    }
    return null
}
