"use client"

import { useEffect, useState } from "react"

/**
 * The current time, refreshed on each minute boundary so a next-run
 * preview does not go stale while the form or details page sits open.
 * Each tick schedules the following boundary, so the delay is recomputed
 * from the wall clock rather than drifting with a fixed period.
 */
export function useMinuteTick(): Date {
    const [now, setNow] = useState(() => new Date())
    useEffect(() => {
        let timeout: ReturnType<typeof setTimeout>
        const tick = () => {
            setNow(new Date())
            timeout = setTimeout(tick, 60_000 - (Date.now() % 60_000) + 50)
        }
        timeout = setTimeout(tick, 60_000 - (Date.now() % 60_000) + 50)
        return () => clearTimeout(timeout)
    }, [])
    return now
}
