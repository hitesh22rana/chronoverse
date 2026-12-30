import { canonicalTimezones, timezoneAliasEntries } from "./timezone-catalog"

/**
 * Presentation parsing for the server cron contract: a standard
 * five-field expression (minute hour day-of-month month day-of-week)
 * or one of the @yearly/@annually/@monthly/@weekly/@daily/@midnight/
 * @hourly descriptors, evaluated as wall-clock time in an IANA
 * timezone. This module owns only what the form needs synchronously:
 * syntax validation with field-level messages, preset and cadence
 * labels, the day-rule explanation, timezone catalog membership and
 * canonicalization, and the timezone-independent calendar-occurrence
 * check (February 30 never occurs anywhere) that the form schema
 * blocks on. Occurrence semantics in a timezone (the next run,
 * spring-forward gaps, fall-back folds, whether a schedule ever
 * occurs in its zone) are not reimplemented here: the form preview
 * computes them with the wallcron library compiled to WebAssembly
 * and run in a worker (see schedule-preview-client.ts), the same
 * engine and version the server uses. The preview is advisory
 * because the bundle embeds Go timezone data while the server reads
 * its deployment image's tzdata package, so around a timezone-rule
 * change they can disagree and the server decides on save.
 *
 * @every, TZ=/CRON_TZ= prefixes and a seconds field are rejected, as
 * are steps over 10000, schedules with no calendar occurrence and
 * the timezones "Local", "Factory" and "localtime". Timezone names
 * are validated against the server-aligned catalog in
 * timezone-catalog.ts, never against the browser's Intl data, which
 * can lag the server's and not know a zone the server accepts.
 * Descriptors are exact-case. A day field starting with "*" carries
 * the Vixie star bit, stepped or not: when either day field is a
 * star field both must match, and only when both are restricted
 * does either matching suffice. Day-of-week 7 is Sunday,
 * canonicalized to 0: ranges step positionally through 7 ("5-7/2"
 * is Friday and Sunday), while "*" and a single value with a step
 * run over the canonical 0-6 span from the canonical start, so
 * "7/2" means the same as "SUN/2" and "0/2", "1/2" is
 * Monday/Wednesday/Friday with no Sunday, and "5/2" is Friday alone.
 * An ambiguous fall-back wall time fires at both of its instants
 * when the minute or hour field starts with "*" (stepped or not),
 * and only at its first instant when both are fixed spellings, so a
 * star field is not equivalent to a range or list spelling the same
 * value set. The label and preset equivalence below depends on that
 * fold distinction, which is why the star bits are parsed here even
 * though occurrence itself is computed by wallcron.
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

export type CronPreset =
    | "every-minute"
    | "every-5-minutes"
    | "every-10-minutes"
    | "every-15-minutes"
    | "every-30-minutes"
    | "hourly"
    | "daily"
    | "weekly"
    | "monthly"
    | "custom"

export const cronPresets: { value: CronPreset; label: string; expression: string | null }[] = [
    { value: "every-minute", label: "Every minute", expression: "* * * * *" },
    { value: "every-5-minutes", label: "Every 5 minutes", expression: "*/5 * * * *" },
    { value: "every-10-minutes", label: "Every 10 minutes", expression: "*/10 * * * *" },
    { value: "every-15-minutes", label: "Every 15 minutes", expression: "*/15 * * * *" },
    { value: "every-30-minutes", label: "Every 30 minutes", expression: "*/30 * * * *" },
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
    /**
     * Largest canonical value; the value sets only ever hold min..max,
     * and "*" and a single value with a step expand up to it.
     */
    max: number
    /**
     * Largest value accepted as written, when it exceeds max and
     * canonicalizes into the range: day-of-week 7 is Sunday (0).
     * Ranges treat it positionally, as the day after Saturday, so
     * "5-7" is Friday through Sunday and "7-7" is Sunday alone, while
     * expansion canonicalizes it to 0.
     */
    inputMax?: number
    names?: string[]
}

const fieldSpecs: FieldSpec[] = [
    { label: "minute", min: 0, max: 59 },
    { label: "hour", min: 0, max: 23 },
    { label: "day of month", min: 1, max: 31 },
    { label: "month", min: 1, max: 12, names: monthNames },
    { label: "day of week", min: 0, max: 6, inputMax: 7, names: weekdayNames },
]

export type ParsedCron = {
    /** Canonical five-field form; descriptors are expanded. */
    expression: string
    minutes: number[]
    hours: number[]
    daysOfMonth: number[]
    months: number[]
    daysOfWeek: number[]
    /**
     * The minute/hour field starts with "*", stepped or not. Either one
     * makes an ambiguous fall-back wall time fire at both instants;
     * with neither, it fires at the first instant only.
     */
    minuteStar: boolean
    hourStar: boolean
    /** The field starts with "*", so the day rule is AND, not OR. */
    dayOfMonthStar: boolean
    dayOfWeekStar: boolean
}

/** Whether ambiguous fall-back wall times fire at both instants. */
function repeatsAmbiguousWallTimes(parsed: ParsedCron): boolean {
    return parsed.minuteStar || parsed.hourStar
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
 * Field-separating whitespace: JavaScript \s plus U+0085 (next
 * line), which Go's strings.Fields splits on but \s does not, so
 * an API-created expression using it stays editable here. The one
 * asymmetry is U+FEFF: \s and trim remove a pasted byte-order
 * mark before submission, while the server grammar itself does
 * not split on it, so the normalized form is what gets submitted
 * and previewed either way.
 */
const cronWhitespaceRun = /[\s\u0085]+/

function collapseCronWhitespace(expression: string): string {
    return expression.split(cronWhitespaceRun).filter(Boolean).join(" ")
}

/**
 * The whitespace normalization submission applies to an expression:
 * trimmed, with every whitespace run collapsed to one space. The
 * preview request and the form schema share it, so an expression
 * pasted with a byte-order mark or other Unicode whitespace
 * previews as the expression that will actually be submitted
 * instead of failing in the worker and succeeding on save.
 */
export function normalizeCronExpressionInput(expression: string): string {
    return collapseCronWhitespace(expression)
}

/** Expands a descriptor and collapses whitespace. */
function normalizeCronExpression(expression: string): string {
    const collapsed = collapseCronWhitespace(expression)
    return cronDescriptors.get(collapsed) ?? collapsed
}

function parseFieldValue(token: string, spec: FieldSpec): number | null {
    if (/^\d+$/.test(token)) {
        const value = Number(token)
        return value >= spec.min && value <= (spec.inputMax ?? spec.max) ? value : null
    }
    if (spec.names) {
        // Folding matches the server's Go Unicode lowercase, whose
        // only non-ASCII fold into these names is U+0130 (İ) to i,
        // so "FRİ" is Friday there and must parse here for an
        // API-created workflow to stay editable. JavaScript
        // lowercase would expand İ to i plus a combining dot, so
        // it is folded explicitly first; the long s in "ſun" and
        // the dotless ı in "frı" stay rejected on both sides.
        const folded = token.replaceAll("İ", "I")
        if (/^[A-Za-z]+$/.test(folded)) {
            const index = spec.names.indexOf(folded.toUpperCase())
            if (index !== -1) return spec.min + index
        }
    }
    return null
}

/**
 * Maps an accepted input value to the value stored in the field's set:
 * day-of-week 7 becomes Sunday 0, every other value is itself. Range
 * endpoints are not canonicalized before expansion, so they keep
 * their positional order ("5-7" is Friday through Sunday).
 */
function canonicalFieldValue(value: number, spec: FieldSpec): number {
    return value > spec.max
        ? spec.min + (value - spec.min) % (spec.max - spec.min + 1)
        : value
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
            // "*" spans the canonical values only: day-of-week "*/2"
            // is Sunday/Tuesday/Thursday/Saturday and "*/7" is Sunday
            // alone, with no eighth written value to step through.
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
            high = value
            if (stepPart !== undefined) {
                // "2/3" means every 3 starting at 2, as in standard
                // cron. The step runs over canonical values up to
                // spec.max from the canonical start, so day-of-week
                // "7/2" starts at Sunday and means the same as
                // "SUN/2" and "0/2", and existing forms keep their
                // meaning: "1/2" is Monday/Wednesday/Friday and "5/2"
                // is Friday alone, with no Sunday appearing from the
                // alias value 7. A stepped range, by contrast, steps
                // positionally through its endpoints: "5-7/2" is
                // Friday and Sunday, "1-7/2" adds Sunday to "1/2".
                low = canonicalFieldValue(value, spec)
                high = spec.max
            }
        }

        for (let value = low; value <= high; value += step) {
            values.add(canonicalFieldValue(value, spec))
        }
    }
    // Every accepted item adds at least its low value, so this is never empty.
    return [...values].sort((a, b) => a - b)
}

/**
 * A field carries the cron star bit when it starts with "*", stepped
 * or not (a stepped star counts, "15,*" does not). On a day field that
 * decides the day-of-month/day-of-week AND/OR rule; on the minute or
 * hour field it decides whether ambiguous fall-back wall times repeat.
 * Both match the server parser.
 */
function isStarField(field: string): boolean {
    return field.startsWith("*")
}

/**
 * Whether a whitespace-normalized expression exceeds the server
 * limit of 256 UTF-8 bytes. Shared by syntax validation and the
 * presentation parser so preset and label equivalence never
 * describe an expression the server and preview reject: a long
 * FRİ list can be within 256 UTF-16 units, parse as a preset, and
 * still be over the byte limit.
 */
function exceedsCronExpressionByteLimit(collapsed: string): boolean {
    return new TextEncoder().encode(collapsed).length > 256
}

/** Parses an expression, or returns null when the server would reject it. */
export function parseCronExpression(expression: string): ParsedCron | null {
    const collapsed = collapseCronWhitespace(expression)
    if (exceedsCronExpressionByteLimit(collapsed)) return null
    if (!collapsed || collapsed.startsWith("@") && !cronDescriptors.has(collapsed)) return null
    if (/^(TZ|CRON_TZ)=/i.test(collapsed)) return null

    const normalized = normalizeCronExpression(collapsed)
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
        minuteStar: isStarField(fields[0]),
        hourStar: isStarField(fields[1]),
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
 * Equivalence also requires the preset's fall-back fold mode: the
 * minute-step, every-minute and hourly presets carry a minute or hour
 * star and fire at both instants of an ambiguous wall time, so the
 * same value sets spelled without either star ("0 0-23 * * *") are
 * custom, while the fixed-time presets fire once and a stepped-star
 * spelling of their single time is custom too. This equivalence is
 * timezone-independent — it takes no timezone — so it does not apply
 * the server canonical key's UTC normalization, under which UTC never
 * folds and "* * * * *" and "0-59 0-23 * * *" compare equal there;
 * the preset and description labels stay fold-distinct in every zone.
 */
export function presetForCronExpression(expression: string): CronPreset {
    const parsed = parseCronExpression(expression)
    if (!parsed) return "custom"
    const [minuteSpec, hourSpec, dayOfMonthSpec, monthSpec, dayOfWeekSpec] = fieldSpecs
    if (!isFullRange(parsed.months, monthSpec)) return "custom"
    const everyDay = matchesEveryDay(parsed)
    const repeats = repeatsAmbiguousWallTimes(parsed)
    if (everyDay && repeats && isFullRange(parsed.hours, hourSpec)) {
        if (isFullRange(parsed.minutes, minuteSpec)) return "every-minute"
        for (const step of [5, 10, 15, 30] as const) {
            if (parsed.minutes.length === 60 / step
                && parsed.minutes.every((minute) => minute % step === 0)) {
                return `every-${step}-minutes`
            }
        }
        if (parsed.minutes.join(",") === "0") return "hourly"
    }
    if (repeats || parsed.minutes.join(",") !== "0" || parsed.hours.join(",") !== "0") return "custom"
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
    const collapsed = collapseCronWhitespace(expression)
    if (!collapsed) return "Cron expression is required"
    if (exceedsCronExpressionByteLimit(collapsed)) {
        return "Cron expression must be at most 256 bytes"
    }
    if (/^(TZ|CRON_TZ)=/i.test(collapsed)) {
        return "Set the timezone in the timezone field instead of a TZ= prefix"
    }
    if (/^@every/i.test(collapsed)) return "@every is not supported; use a five-field cron expression"
    if (collapsed.startsWith("@") && !cronDescriptors.has(collapsed)) {
        return `Unknown descriptor. ${cronHelp}`
    }
    const fields = normalizeCronExpression(collapsed).split(" ").filter(Boolean)
    if (fields.length === 6) return "Seconds are not supported; use five fields without a seconds field"
    if (fields.length !== 5) return `Cron expression must have five fields. ${cronHelp}`
    for (let index = 0; index < fields.length; index++) {
        if (parseField(fields[index], fieldSpecs[index]) === null) {
            const spec = fieldSpecs[index]
            const names = spec.names ? ` or ${spec.names[0]}-${spec.names[spec.names.length - 1]}` : ""
            return `Invalid ${spec.label} field "${fields[index]}" (allowed ${spec.min}-${spec.inputMax ?? spec.max}${names}, with lists, ranges and steps)`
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
 * The advisory message for a schedule the preview shows no
 * occurrence of in its timezone (every occurrence inside a
 * spring-forward gap, as far as the preview's embedded timezone
 * data knows). Not definitive: the server's timezone data can
 * differ and show an occurrence the preview misses, so saving stays
 * allowed and the server decides.
 */
export function cronScheduleOccurrenceWarningMessage(timezone: string): string {
    return `The schedule preview shows no occurrence of this schedule in ${timezone}, so it may never run there. You can still save; the server confirms the schedule on save and rejects it if it never runs there.`
}

/**
 * The advisory message when the preview itself could not be
 * computed (the worker or its WebAssembly bundle failed to load, or
 * timed out): the schedule may still be valid, so saving stays
 * allowed and the server confirms it on save.
 */
export function cronSchedulePreviewUnavailableMessage(timezone: string): string {
    return `The schedule preview is unavailable for ${timezone}. You can still save; the server confirms the schedule on save.`
}

/**
 * The advisory message for a retained stored timezone outside the
 * catalog: submission stays allowed in case a newer server knows it,
 * but this server may reject it, unlike a catalog zone whose
 * preview merely failed to load.
 */
export function cronScheduleRetainedTimezoneMessage(timezone: string): string {
    return `${timezone} is not in the supported timezone list, so the server may reject this schedule on save. Select a listed timezone to resolve this.`
}

/**
 * Whether some calendar date matches the schedule's month and day rule,
 * ignoring timezone transitions. This is the timezone-independent half
 * of occurrence: February 30 and April 31 under the AND rule match no
 * date and can never occur anywhere, while the OR rule rescues e.g.
 * "0 0 31 4 1" (Mondays in April). A schedule with a matching date can
 * still never occur in a particular timezone when every occurrence
 * falls in a spring-forward gap there, but that depends on the zone's
 * transition rules; the wallcron preview judges it advisedly and
 * the server decides on save. Under the OR rule (both day fields restricted) a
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
 * rejected here, because the preview's embedded timezone data can
 * differ from the server's and show no occurrence for a schedule
 * the server accepts; the server is authoritative on save and
 * rejects a schedule that genuinely never occurs in its timezone.
 */
export function validateCronExpression(expression: string, timezone = "UTC", retainedTimezone?: string): string | null {
    const syntaxError = validateCronExpressionSyntax(expression)
    if (syntaxError) return syntaxError
    const timezoneError = validateTimezone(timezone, retainedTimezone)
    if (timezoneError) return timezoneError
    if (!hasCronCalendarOccurrence(expression.trim())) {
        return cronScheduleNeverOccursMessage(canonicalizeTimezone(timezone))
    }
    return null
}

/**
 * Lowercase name -> canonical name the server stores, for every catalog
 * zone and alias. Any-case input folds through this map so display and
 * submission use one consistent spelling; the server also accepts
 * any-case catalog names and stores the canonical spelling.
 */
const canonicalTimezoneByLowerCase = new Map<string, string>([
    ...canonicalTimezones.map((zone) => [zone.toLowerCase(), zone] as const),
    ...timezoneAliasEntries.map(([alias, canonical]) => [alias.toLowerCase(), canonical] as const),
])

/**
 * Whether `timezone` may be submitted: empty means UTC, and any-case
 * catalog names and aliases are accepted. Membership is judged against
 * the server-aligned catalog, not Intl, so a zone the server knows but
 * an older browser does not (America/Coyhaique, added in tzdata 2025b)
 * stays editable and submittable. Host-dependent names ("Local",
 * "Factory", "localtime"), fixed offsets ("+05:30") and unknown names
 * are not in the catalog and are rejected.
 */
export function isValidTimezone(timezone: string, retainedTimezone?: string): boolean {
    const trimmed = timezone.trim()
    if (!trimmed || canonicalTimezoneByLowerCase.has(trimmed.toLowerCase())) return true
    // A stored zone from a server on newer tzdata than the catalog is
    // retained by the picker so it stays visible, and form validation
    // lets that exact value through. Saving with it is still rejected
    // (InvalidArgument) while the server's wallcron catalog does not
    // know it, until wallcron and the catalog catch up. Unknown typed
    // names reject in the form.
    return retainedTimezone !== undefined
        && trimmed.toLowerCase() === retainedTimezone.trim().toLowerCase()
}

export function validateTimezone(timezone: string, retainedTimezone?: string): string | null {
    if (timezone.trim().length > 64) return "Timezone must be at most 64 characters"
    return isValidTimezone(timezone, retainedTimezone)
        ? null
        : "Enter a valid IANA timezone (e.g. America/New_York, Europe/London or UTC)"
}

/**
 * The browser's IANA timezone in canonical catalog form, falling back
 * to UTC when Intl reports none or a name the catalog does not know
 * (defaulting to a zone validation would then reject helps no one).
 */
export function browserTimezone(): string {
    try {
        const zone = Intl.DateTimeFormat().resolvedOptions().timeZone
        if (!zone) return "UTC"
        const canonical = canonicalizeTimezone(zone)
        return isValidTimezone(canonical) ? canonical : "UTC"
    } catch {
        return "UTC"
    }
}

/**
 * Selectable timezone names: the catalog's canonical zones, always
 * including UTC. A current value the catalog does not know (stored by
 * a server on newer tzdata than the catalog) is retained so it stays
 * visible and selectable instead of silently changing.
 */
export function timezoneOptions(current?: string, retainedTimezone?: string): string[] {
    const options = [...canonicalTimezones]
    // Retain both the current value and the stored (retained) value
    // when the catalog omits them, so switching away from a stored
    // newer-server zone does not make it unselectable again.
    for (const value of [current, retainedTimezone]) {
        const trimmed = value?.trim()
        if (!trimmed) continue
        const canonical = canonicalizeTimezone(trimmed, retainedTimezone)
        if (!options.includes(canonical)) options.push(canonical)
    }
    return options.sort((a, b) => a.localeCompare(b))
}

/**
 * Canonical-case timezone name for submission: the form accepts any
 * case and canonicalizes through the catalog for consistent display
 * and submission spelling, e.g.
 * "america/new_york" becomes "America/New_York", the alias
 * "us/eastern" becomes "America/New_York", and "utc"/"etc/utc"/"zulu"
 * become "UTC". Empty means UTC. Unrecognized names are returned as
 * typed; validation rejects them.
 */
export function canonicalizeTimezone(timezone: string, retainedTimezone?: string): string {
    const trimmed = timezone.trim()
    if (!trimmed) return "UTC"
    const canonical = canonicalTimezoneByLowerCase.get(trimmed.toLowerCase())
    if (canonical) return canonical
    // A case variant of the retained stored zone folds back to its
    // exact stored spelling, keeping the retained value stable.
    if (retainedTimezone && trimmed.toLowerCase() === retainedTimezone.trim().toLowerCase()) {
        return retainedTimezone.trim()
    }
    return trimmed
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

/**
 * Plain-English day-rule explanation when both day fields participate
 * (neither covers every day), else null. The AND/OR distinction is the
 * most surprising cron rule, so the form states it explicitly.
 */
export function cronDayRuleExplanation(expression: string): string | null {
    const parsed = parseCronExpression(expression)
    if (!parsed) return null
    const dayOfMonthFull = isFullRange(parsed.daysOfMonth, fieldSpecs[2])
    const dayOfWeekFull = isFullRange(parsed.daysOfWeek, fieldSpecs[4])
    if (dayOfMonthFull || dayOfWeekFull) return null
    return parsed.dayOfMonthStar || parsed.dayOfWeekStar
        ? "Day rule: both the day-of-month and day-of-week must match (AND), because one field starts with *."
        : "Day rule: either the day-of-month or the day-of-week matching is enough (OR), because both fields are restricted."
}

/** A short human-readable summary; falls back to quoting the expression. */
export function describeCronExpression(expression: string): string {
    return cronCadenceLabel(expression) ?? `on cron schedule "${expression.trim()}"`
}

/**
 * The named cadence for an expression ("every 5 minutes", "daily at
 * 09:00"), or null when no short label honestly describes it. Callers
 * that already show the expression itself use null to avoid printing
 * the same schedule twice.
 */
export function cronCadenceLabel(expression: string): string | null {
    const parsed = parseCronExpression(expression)
    if (!parsed) return null
    const { minutes, hours, months } = parsed
    const [minuteSpec, hourSpec, , monthSpec] = fieldSpecs
    const everyMinute = isFullRange(minutes, minuteSpec)
    const everyHour = isFullRange(hours, hourSpec)
    const everyDay = matchesEveryDay(parsed)
    const everyMonth = isFullRange(months, monthSpec)
    const fixedTime = minutes.length === 1 && hours.length === 1
        ? `${pad(hours[0])}:${pad(minutes[0])}`
        : null

    // A cadence label is an equivalence claim, fold included: without a
    // minute or hour star the repeated fall-back hour is skipped, so
    // "0 0-23 * * *" is not every hour, and a star spelling of a single
    // fixed time repeats an ambiguous midnight instead of running once
    // daily. Both stay quoted rather than mislabelled.
    const repeats = repeatsAmbiguousWallTimes(parsed)
    if (repeats && everyMinute && everyHour && everyDay && everyMonth) return "every minute"
    if (repeats && isStepFrom(minutes, minuteSpec) && everyHour && everyDay && everyMonth) {
        return `every ${minutes[1] - minutes[0]} minutes`
    }
    if (repeats && minutes.length === 1 && everyHour && everyDay && everyMonth) {
        return minutes[0] === 0 ? "every hour" : `hourly at minute ${minutes[0]}`
    }
    return repeats
        ? null
        : describeFixedTimeSchedule(parsed, fixedTime, everyDay, everyMonth)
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
