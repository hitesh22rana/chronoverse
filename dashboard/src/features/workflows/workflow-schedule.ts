const displayFormatters = new Map<string, Intl.DateTimeFormat>()

/**
 * A cron occurrence formatted as wall-clock time in the workflow
 * timezone, labelled with the zone it was actually rendered in.
 * The occurrence itself comes from the wallcron preview worker;
 * this only renders it. This is the schedule's next occurrence,
 * not a queued job. A timezone the browser's Intl data cannot
 * resolve (added in a newer tzdata than the browser's) falls back
 * to the UTC instant, which is still the correct occurrence, just
 * not rendered in local wall time, and is labelled UTC rather
 * than with the schedule zone it was not rendered in. Callers
 * must not append their own zone label to the result.
 */
export function formatCronOccurrence(next: Date, timezone: string) {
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
        return `${formatter.format(next)} (${timezone})`
    } catch {
        return `${next.toISOString()} (UTC)`
    }
}
