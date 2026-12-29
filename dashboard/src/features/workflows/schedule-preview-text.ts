import {
    canonicalizeTimezone,
    cronDayRuleExplanation,
    cronScheduleNeverOccursMessage,
    cronScheduleOccurrenceWarningMessage,
    cronSchedulePreviewUnavailableMessage,
    cronScheduleRetainedTimezoneMessage,
    describeCronExpression,
    hasCronCalendarOccurrence,
    isValidTimezone,
    normalizeCronExpressionInput,
    validateCronExpressionSyntax,
    validateTimezone,
} from "./cron-schedule"
import type { SchedulePreviewState } from "./use-schedule-preview"
import { formatCronOccurrence } from "./workflow-schedule"

/**
 * What the form can judge synchronously, before any preview request:
 * nothing to show (a syntax or timezone error is already on the
 * field), a definitive message, or a request for the wallcron
 * WebAssembly worker.
 */
export type SyncSchedulePreview =
    | { kind: "none" }
    | { kind: "message"; message: string }
    | { kind: "request" }

/**
 * Synchronous failures (syntax, timezone, calendar-impossible) and a
 * retained zone outside the catalog are judged here. Everything that
 * depends on the timezone's transition rules, including the next
 * occurrence, is computed by the worker: the same engine and version
 * the server runs, loaded lazily off the main thread.
 */
export function syncSchedulePreview(
    expression: string,
    timezone: string,
    retainedTimezone: string | undefined,
): { zone: string; expression: string; sync: SyncSchedulePreview } {
    const zone = canonicalizeTimezone(timezone)
    // The preview judges and sends the same normalized expression
    // submission sends, so whitespace the form trims on save
    // cannot make the preview disagree with the saved schedule.
    const normalized = normalizeCronExpressionInput(expression)
    if (validateCronExpressionSyntax(normalized) || validateTimezone(timezone, retainedTimezone)) {
        return { zone, expression: normalized, sync: { kind: "none" } }
    }
    if (!hasCronCalendarOccurrence(normalized)) {
        return {
            zone,
            expression: normalized,
            sync: { kind: "message", message: cronScheduleNeverOccursMessage(zone) },
        }
    }
    // A retained stored zone outside the catalog may be rejected by
    // the server, so it gets its own advisory and no preview request:
    // the preview engine's catalog does not know it either.
    if (!isValidTimezone(timezone)) {
        return {
            zone,
            expression: normalized,
            sync: { kind: "message", message: cronScheduleRetainedTimezoneMessage(zone) },
        }
    }
    return { zone, expression: normalized, sync: { kind: "request" } }
}

/**
 * The preview line under the schedule fields. The worker result stays
 * advisory because the bundle embeds Go timezone data while the
 * server reads its deployment image's tzdata package, so a
 * no-occurrence warning never blocks saving and the server confirms
 * or rejects the schedule on save. A non-runnable workflow only has a
 * configured schedule, so the line claims neither that it runs nor a
 * next occurrence.
 */
export function schedulePreviewText(
    sync: SyncSchedulePreview,
    state: SchedulePreviewState,
    expression: string,
    zone: string,
    runnable: boolean,
): string | null {
    if (sync.kind === "none") return null
    if (sync.kind === "message") return sync.message
    const schedule = `${describeCronExpression(expression)} (${zone})`
    const dayRule = cronDayRuleExplanation(expression)
    const dayRuleText = dayRule ? ` ${dayRule}` : ""
    switch (state.status) {
        case "idle":
        case "loading":
            return runnable
                ? `Schedule: ${schedule}. Loading schedule preview...${dayRuleText}`
                : `Configured schedule: ${schedule}.${dayRuleText} Loading schedule preview...`
        case "error":
            // The bridge's own wording for a classified failure
            // (invalid expression or timezone, unavailable timezone
            // data) is more specific than the generic unavailable
            // note, so render it; only a preview that could not be
            // computed at all gets the generic advisory.
            if (state.errorKind === "no_occurrence") {
                return cronScheduleOccurrenceWarningMessage(zone)
            }
            return state.errorKind === "unavailable"
                ? cronSchedulePreviewUnavailableMessage(zone)
                : state.message
        case "success": {
            if (!runnable) return `Configured schedule: ${schedule}.${dayRuleText}`
            const next = formatCronOccurrence(state.next, zone, state.nextOffsetSeconds)
            return `Runs ${schedule}. Next cron occurrence: ${next}.${dayRuleText} Preview is advisory; the server confirms the schedule on save.`
        }
    }
}
