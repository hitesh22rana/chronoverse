import { describeCronExpression, nextCronRun } from "@/features/workflows/cron-schedule"

/** "daily at 09:00 (America/New_York)" for cards and the details page. */
export function formatWorkflowSchedule(cronExpression: string | undefined, timezone: string | undefined) {
    if (!cronExpression?.trim()) return "No schedule"
    return `${describeCronExpression(cronExpression)} (${timezone?.trim() || "UTC"})`
}

const displayFormatters = new Map<string, Intl.DateTimeFormat>()

/** Next run formatted as wall-clock time in the workflow timezone. */
export function formatNextWorkflowRun(cronExpression: string | undefined, timezone: string | undefined, from: Date = new Date()) {
    const zone = timezone?.trim() || "UTC"
    const next = nextCronRun(cronExpression ?? "", zone, from)
    if (!next) return null
    try {
        let formatter = displayFormatters.get(zone)
        if (!formatter) {
            formatter = new Intl.DateTimeFormat(undefined, {
                timeZone: zone,
                weekday: "short",
                year: "numeric",
                month: "short",
                day: "numeric",
                hour: "2-digit",
                minute: "2-digit",
                hourCycle: "h23",
            })
            displayFormatters.set(zone, formatter)
        }
        return formatter.format(next)
    } catch {
        return next.toISOString()
    }
}
