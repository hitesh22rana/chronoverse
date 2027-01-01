let displayFormatter: Intl.DateTimeFormat | null = null

/**
 * A cron occurrence formatted as wall-clock time in the workflow
 * timezone, labelled with that zone. The occurrence and its UTC
 * offset at that instant both come from the wallcron preview
 * worker, whose embedded timezone data computed them; rendering
 * shifts the instant by the offset and formats the result as UTC,
 * so the browser's Intl timezone rules never decide the local
 * time. That matters for a zone the browser recognizes but whose
 * rules changed after its Intl data shipped (a permanent
 * daylight-time adoption, say): Intl would render the correct
 * instant at the wrong local time, while the offset renders the
 * wall time the schedule actually fires at. Intl still supplies
 * the locale's weekday and month names. This is the schedule's
 * next occurrence, not a queued job.
 */
export function formatCronOccurrence(next: Date, timezone: string, offsetSeconds: number) {
    const wallClock = new Date(next.getTime() + offsetSeconds * 1000)
    try {
        displayFormatter ??= new Intl.DateTimeFormat(undefined, {
            timeZone: "UTC",
            weekday: "short",
            year: "numeric",
            month: "short",
            day: "numeric",
            hour: "2-digit",
            minute: "2-digit",
            hourCycle: "h23",
        })
        return `${displayFormatter.format(wallClock)} (${timezone})`
    } catch {
        // No locale data at all: the shifted instant's ISO form is
        // still the schedule zone's wall time, so it keeps the
        // schedule zone label rather than claiming UTC.
        return `${wallClock.toISOString().replace(/\.000Z$/, "")} (${timezone})`
    }
}
