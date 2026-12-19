import { describeCronExpression, nextCronRun } from "@/features/workflows/cron-schedule"

/** "daily at 09:00 (America/New_York)" for cards and the details page. */
export function formatWorkflowSchedule(cronExpression: string, timezone: string) {
    return `${describeCronExpression(cronExpression)} (${timezone})`
}

const displayFormatters = new Map<string, Intl.DateTimeFormat>()

/**
 * Next cron occurrence formatted as wall-clock time in the workflow
 * timezone. This is the schedule's next occurrence, not a queued job.
 */
export function formatNextCronOccurrence(cronExpression: string, timezone: string, from: Date = new Date()) {
    const next = nextCronRun(cronExpression, timezone, from)
    if (!next) return null
    try {
        let formatter = displayFormatters.get(timezone)
        if (!formatter) {
            formatter = new Intl.DateTimeFormat(undefined, {
                timeZone: timezone,
                weekday: "short",
                year: "numeric",
                month: "short",
                day: "numeric",
                hour: "2-digit",
                minute: "2-digit",
                hourCycle: "h23",
            })
            displayFormatters.set(timezone, formatter)
        }
        return formatter.format(next)
    } catch {
        return next.toISOString()
    }
}
