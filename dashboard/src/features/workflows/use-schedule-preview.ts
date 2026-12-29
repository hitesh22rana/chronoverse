"use client"

import { useEffect, useState } from "react"
import {
    sharedSchedulePreviewClient,
    type SchedulePreviewClient,
    type SchedulePreviewErrorKind,
} from "./schedule-preview-client"

export type SchedulePreviewState =
    | { status: "idle" }
    | { status: "loading" }
    | { status: "success"; next: Date; timezone: string }
    | { status: "error"; errorKind: SchedulePreviewErrorKind; message: string }

/**
 * How long typing pauses before a preview request is sent. The
 * worker answers in order, so sending every keystroke would queue
 * evaluations for expressions nobody is looking at any more; the
 * loading state still shows immediately.
 */
const previewDebounceMs = 150

type SettledPreview = {
    expression: string
    timezone: string
    state: SchedulePreviewState
}

/**
 * The next-occurrence preview for a schedule, computed in the
 * wallcron WebAssembly worker. A null expression is idle (the form
 * has a synchronous syntax or timezone error to show instead, or the
 * schedule is not previewable). A response for superseded inputs
 * never overwrites a newer preview. Changing the expression or
 * timezone shows loading until the new inputs settle, but a refresh
 * for the same expression and timezone (the form re-previews on
 * each minute tick so the next occurrence does not go stale) keeps
 * showing the previous settled result until the refresh lands,
 * instead of flashing the loading line every minute. A worker
 * failure is an error state the form renders as an advisory
 * preview-unavailable note; it never blocks saving.
 */
export function useSchedulePreview(
    expression: string | null,
    timezone: string,
    after: Date,
    client: SchedulePreviewClient = sharedSchedulePreviewClient(),
): SchedulePreviewState {
    const afterMs = after.getTime()
    const key = expression ? `${expression}\0${timezone}\0${afterMs}` : null
    const [settled, setSettled] = useState<SettledPreview | null>(null)

    useEffect(() => {
        if (!key || !expression) return
        let cancelled = false
        const timer = setTimeout(() => {
            client.preview({ expression, timezone, after: new Date(afterMs) }).then(
                (result) => {
                    if (cancelled) return
                    setSettled({
                        expression,
                        timezone,
                        state: result.ok
                            ? { status: "success", next: result.next, timezone: result.timezone }
                            : { status: "error", errorKind: result.errorKind, message: result.message },
                    })
                },
                () => {
                    if (cancelled) return
                    setSettled({
                        expression,
                        timezone,
                        state: {
                            status: "error",
                            errorKind: "unavailable",
                            message: "Schedule preview is unavailable",
                        },
                    })
                },
            )
        }, previewDebounceMs)
        return () => {
            cancelled = true
            clearTimeout(timer)
        }
    }, [key, expression, timezone, afterMs, client])

    if (!key || !expression) return { status: "idle" }
    return settled?.expression === expression && settled.timezone === timezone
        ? settled.state
        : { status: "loading" }
}
