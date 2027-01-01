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
    | { status: "success"; next: Date; nextOffsetSeconds: number; timezone: string }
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
 * instead of flashing the loading line every minute. That courtesy
 * ends at an idle gap and at the occurrence itself: going idle
 * (the expression became invalid or unpreviewable) clears the
 * settled result, so re-entering the same expression later loads
 * afresh instead of resurrecting a preview from before the gap,
 * and a settled success whose next occurrence is no longer after
 * the requested instant is stale and shows loading until the
 * refresh lands. A worker failure is an error state the form
 * renders as an advisory preview-unavailable note; it never blocks
 * saving.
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
    // Idle ends the settled preview's life: the same expression
    // re-entered after an idle gap must load afresh, not resurrect
    // the pre-gap result. Adjusted during render, as React
    // prescribes for state that resets when an input changes, so
    // no render ever pairs the new inputs with the cleared result.
    const [previousKey, setPreviousKey] = useState(key)
    if (key !== previousKey) {
        setPreviousKey(key)
        if (!key) setSettled(null)
    }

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
                            ? {
                                status: "success",
                                next: result.next,
                                nextOffsetSeconds: result.nextOffsetSeconds,
                                timezone: result.timezone,
                            }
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
    const settledState = settled?.expression === expression && settled.timezone === timezone
        ? settled.state
        : null
    if (!settledState) return { status: "loading" }
    // A settled success at or before the requested instant is no
    // longer the next occurrence (a suspended tab waking past it,
    // for example); the refresh for the new instant is already in
    // flight, so show loading rather than the passed occurrence.
    if (settledState.status === "success" && settledState.next.getTime() <= afterMs) {
        return { status: "loading" }
    }
    return settledState
}
