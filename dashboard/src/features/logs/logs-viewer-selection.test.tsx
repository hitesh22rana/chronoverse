// @vitest-environment jsdom
/**
 * Mounted interaction tests for the log viewer: deep-link line selection,
 * scroll correction, paging and dataset changes.
 *
 * Boundaries only: the transport (`@/lib/api/client`), the Next.js navigation
 * hooks, `sonner`, and the virtualization/scroll surface (`react-virtuoso`),
 * which jsdom cannot lay out. `LogsViewer`, `useJobLogs`, `useLogSelection`,
 * `LogRow` and react-query all run for real, so the assertions are about what a
 * user sees (highlighted rows, permalink fragment, paged rows, warnings) and
 * about the scroll commands the viewer issues.
 */
import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { useEffect, useState } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { MockInstance } from "vitest"

import * as coordinator from "@/features/auth/account-coordination"
import { apiEndpoints } from "@/lib/api/endpoints"
import { queryKeys } from "@/lib/api/query-keys"
import { LogsViewer } from "./logs-viewer"

const mocks = vi.hoisted(() => ({
    pathname: "/workflows/w1/jobs/j1",
    search: "",
    push: vi.fn(),
    replace: vi.fn(),
    fetchApi: vi.fn(),
    fetchApiJson: vi.fn(),
    toast: { error: vi.fn(), success: vi.fn(), warning: vi.fn(), dismiss: vi.fn() },
    notify: null as null | (() => void),
    virtuosoProps: null as null | Record<string, (..._args: unknown[]) => unknown>,
    scrollToIndex: vi.fn(),
    scrollIntoView: vi.fn(),
    scrollTo: vi.fn(),
    objectUrls: [] as string[],
    anchorClick: null as unknown as MockInstance<() => void>,
}))

vi.mock("react-virtuoso", async () => {
    const React = await import("react")
    const Virtuoso = React.forwardRef(function Virtuoso(props: any, ref: React.Ref<unknown>) {
        mocks.virtuosoProps = props
        React.useImperativeHandle(ref, () => ({
            scrollToIndex: mocks.scrollToIndex,
            scrollIntoView: mocks.scrollIntoView,
            scrollTo: mocks.scrollTo,
        }), [])
        const rows: React.ReactElement[] = []
        for (let index = 0; index < props.totalCount; index += 1) {
            rows.push(React.createElement("div", { key: index, "data-virtuoso-row": index }, props.itemContent(index, index)))
        }
        return React.createElement("div", { "data-testid": "virtuoso-list", ref: props.scrollerRef }, rows)
    })
    return { Virtuoso }
})

vi.mock("next/navigation", () => ({
    usePathname: () => mocks.pathname,
    useRouter: () => ({ push: mocks.push, replace: mocks.replace }),
    useSearchParams: () => new URLSearchParams(mocks.search),
}))

vi.mock("sonner", () => ({ toast: mocks.toast, Toaster: () => null }))

vi.mock("@/lib/api/client", () => ({
    fetchApi: mocks.fetchApi,
    fetchApiJson: mocks.fetchApiJson,
    createIdempotencyKey: () => "idempotency-key",
}))

const workflow = {
    id: "w1",
    name: "Retention job",
    kind: "CONTAINER",
    payload: JSON.stringify({ image: "alpine:latest" }),
    build_status: "COMPLETED",
    schedule: { cron_expression: "*/5 * * * *", timezone: "UTC" },
    max_consecutive_job_failures_allowed: 3,
    log_retention: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    config_revision: 1,
}

const log = (sequenceNum: number, label: string) => ({
    event_id: `e:${sequenceNum}`,
    sequence_num: sequenceNum,
    message: `${label} ${sequenceNum}`,
    timestamp: new Date(Date.UTC(2026, 0, 1, 0, 0, sequenceNum)).toISOString(),
    stream: "stdout",
})

/** Newest-first retained pages, as the jobs service returns them. */
const newerPage = {
    id: "j1",
    workflow_id: "w1",
    logs: Array.from({ length: 20 }, (_, index) => log(40 - index, "retained")),
    cursor: "page-2",
}
const olderPage = {
    id: "j1",
    workflow_id: "w1",
    logs: Array.from({ length: 20 }, (_, index) => log(20 - index, "retained")),
}
const searchPage = {
    id: "j1",
    workflow_id: "w1",
    logs: Array.from({ length: 40 }, (_, index) => log(40 - index, "hit")),
    highlight_token: "timeout",
}

const row = (lineNumber: number) => document.querySelector<HTMLElement>(`[data-line-number="${lineNumber}"]`)!
/** The row body button; the first button in a row is the line-options trigger. */
const rowButton = (lineNumber: number) => row(lineNumber).querySelector('button[aria-label="Select log entry"]') as HTMLButtonElement
const visibleLines = () =>
    [...document.querySelectorAll("[data-line-number]")].map((element) => Number(element.getAttribute("data-line-number")))
const selectionRangeCount = () => window.getSelection()?.rangeCount ?? 0
/** Selects a row's text, as dragging across the log would leave behind. */
const selectRowText = (lineNumber: number) => {
    const range = document.createRange()
    range.selectNodeContents(row(lineNumber))
    const selection = window.getSelection()!
    selection.removeAllRanges()
    selection.addRange(range)
}
/**
 * Neither jsdom nor React rethrows an exception thrown inside an event listener:
 * jsdom reports it as an `error` event on the window, and React 19 does the same
 * for handlers it dispatches. So a handler that misbehaves synchronously is
 * only visible if the test collects those errors itself — an async throw would
 * instead surface as an unhandled rejection, which this does not observe.
 * Nothing else in this file raises either, so an empty result means the
 * handlers behaved.
 */
const windowErrorsWhile = async (dispatch: () => void) => {
    const errors: string[] = []
    const onError = (event: ErrorEvent) => { errors.push(event.message) }
    window.addEventListener("error", onError)
    try {
        await act(async () => {
            dispatch()
        })
    } finally {
        window.removeEventListener("error", onError)
    }
    return errors
}
const isSelected = (lineNumber: number) => row(lineNumber).getAttribute("data-selected") !== null
const fragment = () => window.location.hash
const clickLine = async (lineNumber: number, shiftKey = false) => {
    await act(async () => {
        fireEvent.click(rowButton(lineNumber), { shiftKey, detail: 1 })
    })
}
/**
 * Waits for a real animation frame, then one macrotask. The re-arm queued by the
 * component is scheduled with `requestAnimationFrame` and jsdom runs every callback
 * registered for a frame in order, so waiting on a frame of our own is what makes
 * the component's callback count — a fixed sleep only loses that guarantee when the
 * runner is busy enough to push the frame past it.
 */
const flushFrame = async () => {
    await act(async () => {
        await new Promise<void>((resolve) => {
            requestAnimationFrame(() => { setTimeout(resolve, 0) })
        })
    })
}

function renderViewer(jobStatus = "COMPLETED", queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
})) {

    // Subscribes the tree so the fake router can re-render after a push, the
    // way the Next.js router would after a real navigation.
    function Harness({ status }: { status: string }) {
        const [, setTick] = useState(0)
        useEffect(() => {
            mocks.notify = () => setTick((value) => value + 1)
            return () => {
                mocks.notify = null
            }
        }, [])
        return <LogsViewer workflowId="w1" jobId="j1" jobStatus={status} completedAt="2026-01-01T00:00:30Z" />
    }

    const view = render(
        <QueryClientProvider client={queryClient}>
            <Harness status={jobStatus} />
        </QueryClientProvider>,
    )
    return {
        ...view,
        setJobStatus: (next: string) => view.rerender(
            <QueryClientProvider client={queryClient}>
                <Harness status={next} />
            </QueryClientProvider>,
        ),
    }
}

const rangeChanged = async (startIndex: number, endIndex: number) => {
    await act(async () => {
        mocks.virtuosoProps?.rangeChanged({ startIndex, endIndex })
    })
}
const endReached = async () => {
    await act(async () => {
        mocks.virtuosoProps?.endReached()
    })
}

/** jsdom implements none of these; `installDomStubs` stands in for them. */
const pointerCaptureMembers = [
    "hasPointerCapture",
    "setPointerCapture",
    "releasePointerCapture",
    "scrollIntoView",
] as const

/** Captured before the first stub is installed, so `afterEach` can undo it. */
const originalPointerCaptureDescriptors = pointerCaptureMembers.map((member) =>
    Object.getOwnPropertyDescriptor(Element.prototype, member)
)

let clipboardDescriptor: PropertyDescriptor | undefined

beforeEach(() => {
    clipboardDescriptor = Object.getOwnPropertyDescriptor(navigator, "clipboard")
    window.history.replaceState(null, "", "/workflows/w1/jobs/j1")
    mocks.pathname = "/workflows/w1/jobs/j1"
    mocks.search = ""
    mocks.notify = null
    mocks.virtuosoProps = null
    mocks.scrollToIndex.mockReset()
    mocks.scrollIntoView.mockReset()
    mocks.scrollTo.mockReset()
    mocks.objectUrls.length = 0
    // jsdom implements neither object URLs nor anchor downloads.
    const UrlWithObjectUrls = class extends URL {}
    const urlStub = UrlWithObjectUrls as unknown as { createObjectURL: () => string, revokeObjectURL: (_url: string) => void }
    urlStub.createObjectURL = () => {
        const url = `blob:http://localhost/${mocks.objectUrls.length + 1}`
        mocks.objectUrls.push(url)
        return url
    }
    urlStub.revokeObjectURL = () => {}
    vi.stubGlobal("URL", UrlWithObjectUrls)
    mocks.anchorClick = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
    const navigate = (url: string) => {
        const parsed = new URL(url, "http://localhost")
        mocks.pathname = parsed.pathname
        mocks.search = parsed.searchParams.toString()
        mocks.notify?.()
    }
    mocks.push.mockClear().mockImplementation(navigate)
    mocks.replace.mockClear().mockImplementation(navigate)
    mocks.fetchApi.mockReset()
    mocks.fetchApiJson.mockReset().mockImplementation(async (url: string) => {
        if (url.includes("/logs/search")) return searchPage
        if (url.includes("cursor=page-2")) return olderPage
        if (url.includes("/logs")) return newerPage
        if (url.includes("/workflows/w1")) return workflow
        throw new Error(`unexpected transport call: ${url}`)
    })
    mocks.toast.error.mockClear()
    mocks.toast.success.mockClear()
    mocks.toast.warning.mockClear()
    installDomStubs()
})

afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    // The debounce test below scopes fake timers to itself; this is the net for a
    // failure that leaves them installed, so no later test inherits a clock. It
    // runs after the mock restore so restoring a timer spy cannot be undone here.
    vi.useRealTimers()
    vi.unstubAllGlobals()
    // Tests assign the hash directly, so clear it here too: a test that starts
    // by asserting "no selection" must not inherit the previous test's anchor.
    window.history.replaceState(null, "", "/workflows/w1/jobs/j1")
    // `userEvent.setup()` and the clipboard test below both replace the
    // descriptor; put the one this file started with back.
    if (clipboardDescriptor) {
        Object.defineProperty(navigator, "clipboard", clipboardDescriptor)
    } else {
        Reflect.deleteProperty(navigator, "clipboard")
    }
    restoreDomStubs()
})

const loadedLines = (count: number) =>
    waitFor(() => expect(visibleLines()).toHaveLength(count))

/**
 * The viewer's search box settles for 500 ms before it applies a query
 * (`logs-viewer.tsx`). Neither number is exported, so the tests wait comfortably
 * past the window and separately check that nothing has been sent partway through
 * it, which is what makes the wait a debounce rather than an upper bound.
 */
const DEBOUNCE_SETTLE_MS = 600
const BEFORE_DEBOUNCE_SETTLE_MS = 300

it("pages in older logs once per end-reached while a page request is in flight", async () => {
    let releasePage: (() => void) | null = null
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("/logs/search")) return searchPage
        if (url.includes("cursor=page-2")) {
            await new Promise<void>((resolve) => {
                releasePage = resolve
            })
            return olderPage
        }
        if (url.includes("/logs")) return newerPage
        return workflow
    })

    renderViewer()
    await loadedLines(20)
    expect(visibleLines()).toEqual(Array.from({ length: 20 }, (_, index) => index + 1))

    // A page request is requested once, and further end-reached signals while it
    // is still in flight do not queue another one.
    await endReached()
    await waitFor(() => expect(pageRequests()).toHaveLength(1))
    await rangeChanged(15, 19)
    await endReached()
    await endReached()
    expect(pageRequests()).toHaveLength(1)

    await act(async () => {
        releasePage?.()
    })
    await loadedLines(40)

    // The exhausted cursor stops further paging.
    await endReached()
    await waitFor(() => expect(screen.getByText("retained 1")).toBeTruthy())
    expect(pageRequests()).toHaveLength(1)
})

it("follows a deep link past the loaded page, scrolls once, and corrects the rendered range", async () => {
    window.history.replaceState(null, "", "#L30")

    renderViewer()
    await loadedLines(20)
    await loadedLines(40)

    expect(pageRequests()).toHaveLength(1)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledTimes(1))
    expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 29, align: "start" })
    expect(screen.getByText("retained 11")).toBeTruthy()

    // A rendered range that excludes the target must not trigger a correction.
    await rangeChanged(0, 10)
    expect(mocks.scrollIntoView).not.toHaveBeenCalled()

    await rangeChanged(25, 39)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1))
    const [correction] = mocks.scrollIntoView.mock.calls[0] as unknown as [Record<string, unknown>]
    expect(correction.index).toBe(29)
    expect(correction.align).toBe("start")
    const calculateViewLocation = correction.calculateViewLocation as (_args: { locationParams: Record<string, unknown> }) => Record<string, unknown>
    expect(calculateViewLocation({ locationParams: { index: 29, offsetTop: 10 } })).toEqual({ index: 29, offsetTop: 10, align: "start" })

    // Completing the correction latches it: the same selection is not corrected
    // again by later range updates.
    const done = correction.done as () => void
    await act(async () => {
        done()
    })
    await rangeChanged(25, 39)
    await rangeChanged(29, 39)
    expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1)
})

it("re-scrolls a preserved deep link when the dataset changes through history navigation", async () => {
    // A shareable link that carries both a filter and a selection: opening it
    // scrolls the selection inside the filtered dataset.
    mocks.search = "stream=stderr"
    window.history.replaceState(null, "", "?stream=stderr#L30")

    renderViewer()
    await waitFor(() => expect(screen.getByText("hit 1")).toBeTruthy())
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 29, align: "start" }))
    await rangeChanged(25, 39)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1))
    await act(async () => {
        (mocks.scrollIntoView.mock.calls[0][0] as { done: () => void }).done()
    })
    expect(pageRequests()).toHaveLength(0)

    // Back navigation drops the filter but keeps the selected line. The
    // selection must be re-established and scrolled in the new dataset instead
    // of being assumed already visible.
    await act(async () => {
        window.history.replaceState(null, "", `${window.location.pathname}#L30`)
        mocks.search = ""
        mocks.notify?.()
        window.dispatchEvent(new PopStateEvent("popstate"))
    })

    await waitFor(() => expect(screen.getByText("retained 1")).toBeTruthy())
    await loadedLines(40)
    await waitFor(() => expect(pageRequests()).toHaveLength(1))
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledTimes(2))
    expect(mocks.scrollToIndex).toHaveBeenLastCalledWith({ index: 29, align: "start" })

    // The rendered-range correction is re-armed for the new dataset too.
    await rangeChanged(25, 39)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(2))
    expect((mocks.scrollIntoView.mock.calls[1][0] as { index: number }).index).toBe(29)
})

it.each([
    ["#L99", "Log line 99 is unavailable"],
    ["#L99-L120", "Some selected log lines are unavailable"],
    ["#L7", null],
])("warns once when a deep-linked selection cannot be resolved (%s)", async (hash, warning) => {
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("/logs/search")) return searchPage
        if (url.includes("/logs")) return { ...newerPage, cursor: undefined }
        return workflow
    })
    window.location.hash = hash

    const view = renderViewer()
    await loadedLines(20)

    if (warning) {
        await waitFor(() => expect(mocks.toast.warning).toHaveBeenCalledTimes(1))
        expect(mocks.toast.warning).toHaveBeenCalledWith(warning)
        expect(pageRequests()).toHaveLength(0)
    } else {
        expect(mocks.toast.warning).not.toHaveBeenCalled()
        await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 6, align: "start" }))
    }

    // Re-rendering the same view must not repeat the warning.
    view.setJobStatus("COMPLETED")
    await rangeChanged(0, 19)
    expect(mocks.toast.warning).toHaveBeenCalledTimes(warning ? 1 : 0)
})

it("does not repeat an unavailable warning when the address re-delivers the same line", async () => {
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("/logs/search")) return searchPage
        if (url.includes("/logs")) return { ...newerPage, cursor: undefined }
        return workflow
    })
    window.location.hash = "#L99"

    renderViewer()
    await loadedLines(20)
    await waitFor(() => expect(mocks.toast.warning).toHaveBeenCalledTimes(1))

    // Following the same link again re-selects the same missing line, which the
    // reader has already been told about: the viewer must not nag twice.
    await act(async () => {
        setFragment("#L99")
    })
    expect(mocks.toast.warning).toHaveBeenCalledTimes(1)
    expect(mocks.toast.warning).toHaveBeenCalledWith("Log line 99 is unavailable")
})

it("keeps a resolved deep link in place when the address re-delivers it", async () => {
    window.location.hash = "#L30"

    renderViewer()
    await loadedLines(20)
    await loadedLines(40)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledTimes(1))
    await rangeChanged(25, 39)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1))
    await act(async () => {
        (mocks.scrollIntoView.mock.calls[0][0] as { done: () => void }).done()
    })

    // Re-entering the same link finds the line already scrolled into place, so the
    // reader keeps their position instead of being yanked back. A re-arm is queued
    // in an animation frame, which jsdom does not flush inside `act`, so the test
    // waits one out before reading the counts: without the wait they would still
    // read 1 and 1 for the wrong reason.
    await act(async () => {
        setFragment("#L30")
    })
    await flushFrame()
    expect(mocks.scrollToIndex).toHaveBeenCalledTimes(1)
    expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1)
})

it("completes an armed correction through an unrelated render", async () => {
    window.history.replaceState(null, "", "#L8")
    renderViewer()
    await loadedLines(20)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 7, align: "start" }))
    await act(async () => {
        mocks.virtuosoProps?.rangeChanged({ startIndex: 0, endIndex: 19 })
        fireEvent.focus(screen.getByPlaceholderText("Search logs... (Ctrl+F)"))
    })
    await flushFrame()
    expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1)
})

it.each(["no reopen", "same event", "different event"])("preserves the scroll after a live prepend unless a link selects a different event (%s)", async (reopen) => {
    const source = new class extends EventTarget { close() {} }()
    vi.stubGlobal("EventSource", vi.fn(function () { return source }))
    window.history.replaceState(null, "", "#L4")
    renderViewer("RUNNING")
    await loadedLines(20)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledTimes(1))
    await rangeChanged(0, 19)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1))
    await act(async () => {
        (mocks.scrollIntoView.mock.calls[0][0] as { done: () => void }).done()
    })
    await act(async () => {
        source.dispatchEvent(new MessageEvent("log", { data: JSON.stringify(log(41, "live")) }))
    })
    await screen.findByText("live 41")
    expect(fragment()).toBe("#L5")
    expect(isSelected(5)).toBe(true)
    await flushFrame()
    expect(mocks.scrollToIndex).toHaveBeenCalledTimes(1)
    if (reopen === "no reopen") return

    await act(async () => { setFragment(reopen === "same event" ? "#L5" : "#L4") })
    if (reopen === "same event") {
        await flushFrame()
        expect(isSelected(5)).toBe(true)
        expect(mocks.scrollToIndex).toHaveBeenCalledTimes(1)
    } else {
        expect(isSelected(4)).toBe(true)
        expect(row(4).textContent).toContain("retained 38")
        await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledTimes(2))
        expect(mocks.scrollToIndex).toHaveBeenLastCalledWith({ index: 3, align: "start" })
    }
})

it.each(["idle", "pending", "batched"])("clears the range when a delayed live row separates selected events (%s refresh)", async (refresh) => {
    const source = new class extends EventTarget { close() {} }()
    vi.stubGlobal("EventSource", vi.fn(function () { return source }))
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    renderViewer("RUNNING", client)
    await loadedLines(20)

    await act(async () => {
        source.dispatchEvent(new MessageEvent("log", { data: JSON.stringify(log(42, "live")) }))
    })
    await screen.findByText("live 42")
    await clickLine(1)
    await clickLine(2, true)
    expect(fragment()).toBe("#L1-L2")

    const pending = Promise.withResolvers<typeof newerPage>()
    if (refresh !== "idle") {
        mocks.fetchApiJson.mockReturnValueOnce(pending.promise)
        await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
        await waitFor(() => expect(mocks.fetchApiJson.mock.calls.filter(([url]) => url.includes("/logs"))).toHaveLength(2))
    }

    const settled = Promise.withResolvers<void>()
    const unsubscribe = client.getQueryCache().subscribe((event) => {
        if (event.type === "updated" && event.action.type === "success" && event.query.queryKey[0] === "job-logs") {
            settled.resolve()
        }
    })
    try {
        await act(async () => {
            source.dispatchEvent(new MessageEvent("log", { data: JSON.stringify(log(41, "delayed")) }))
            if (refresh === "batched") {
                pending.resolve({ ...newerPage, cursor: "refreshed-cursor" })
                await settled.promise
            }
        })
    } finally {
        unsubscribe()
    }
    await screen.findByText("delayed 41")
    expect(fragment()).toBe("")
    expect([1, 2, 3].map(isSelected)).toEqual([false, false, false])
    await act(async () => { pending.resolve(newerPage) })
})

it.each([
    ["older page", olderPage.logs, 41, "#L5"],
    ["refresh with unchanged positions", [...newerPage.logs, log(20, "indexed")], 22, "#L5"],
    ["refresh with shifted positions", [log(42, "indexed"), ...newerPage.logs], 22, ""],
    ["refresh with a removed row masked by the live prepend", newerPage.logs.slice(1), 20, ""],
    ["cursor-only refresh after the prepend", newerPage.logs, 21, "#L5"],
] satisfies [string, typeof newerPage.logs, number, string][])(
    "checks a live prepend batched with %s",
    async (read, logs, expectedCount, expectedFragment) => {
        const source = new class extends EventTarget { close() {} }()
        vi.stubGlobal("EventSource", vi.fn(function () { return source }))
        const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
        renderViewer("RUNNING", client)
        await loadedLines(20)
        await clickLine(4)

        const isPage = read === "older page"
        const pending = Promise.withResolvers<typeof olderPage | typeof newerPage>()
        mocks.fetchApiJson.mockReturnValueOnce(pending.promise)
        if (isPage) await endReached()
        else await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
        await waitFor(() => expect(mocks.fetchApiJson.mock.calls.filter(([url]) => url.includes("/logs"))).toHaveLength(2))
        const arrivesBeforeRead = read === "cursor-only refresh after the prepend"
        const prepend = () => source.dispatchEvent(new MessageEvent("log", { data: JSON.stringify(log(41, "live")) }))
        const settled = Promise.withResolvers<void>()
        const unsubscribe = client.getQueryCache().subscribe((event) => {
            if (event.type === "updated" && event.action.type === "success" && event.query.queryKey[0] === "job-logs") {
                if (!arrivesBeforeRead) prepend()
                settled.resolve()
            }
        })
        try {
            await act(async () => {
                if (arrivesBeforeRead) prepend()
                pending.resolve(isPage ? olderPage : { ...newerPage, logs, cursor: "refreshed-cursor" })
                await settled.promise
            })
        } finally {
            unsubscribe()
        }
        await screen.findByText("live 41")
        await loadedLines(expectedCount)
        expect(fragment()).toBe(expectedFragment)
        expect(isSelected(5)).toBe(expectedFragment === "#L5")
    },
)

it("drops a rendered-range correction whose selection was replaced first", async () => {
    window.location.hash = "#L30"

    renderViewer()
    await loadedLines(20)
    await loadedLines(40)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 29, align: "start" }))

    // A range change schedules a correction for line 30; moving the selection in
    // the same turn replaces it before the browser paints a frame.
    await act(async () => {
        mocks.virtuosoProps?.rangeChanged({ startIndex: 25, endIndex: 39 })
        setFragment("#L35")
    })

    // Only the surviving selection is corrected. Scrolling to the replaced line
    // would move the reader away from the line they just asked for.
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenLastCalledWith({ index: 34, align: "start" }))
    await rangeChanged(34, 39)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1))
    expect((mocks.scrollIntoView.mock.calls[0][0] as { index: number }).index).toBe(34)
})

it.each([false, true])("restores a permalink scroll only if refresh remounts the list (fails=%s)", async (fails) => {
    window.history.replaceState(null, "", "#L18")
    renderViewer()
    await loadedLines(20)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 17, align: "start" }))
    await rangeChanged(13, 19)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1))
    await act(async () => {
        (mocks.scrollIntoView.mock.calls[0][0] as { done: () => void }).done()
    })
    const originalList = screen.getByTestId("virtuoso-list")
    const refresh = () => userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
    if (fails) {
        mocks.fetchApiJson.mockRejectedValueOnce(new Error("refresh failed"))
        await refresh()
        await screen.findByText("refresh failed")
        expect(screen.queryByTestId("virtuoso-list")).toBeNull()
    }
    mocks.fetchApiJson.mockResolvedValueOnce({ ...newerPage, logs: [...newerPage.logs.slice(0, -1), log(21, "refreshed")] })
    await refresh()
    await screen.findByText("refreshed 21")

    expect(fragment()).toBe("#L18")
    expect(isSelected(18)).toBe(true)
    if (fails) {
        expect(screen.getByTestId("virtuoso-list")).not.toBe(originalList)
        await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledTimes(2))
        expect(mocks.scrollToIndex).toHaveBeenLastCalledWith({ index: 17, align: "start" })
    } else {
        expect(screen.getByTestId("virtuoso-list")).toBe(originalList)
        await flushFrame()
        expect(mocks.scrollToIndex).toHaveBeenCalledTimes(1)
    }
})

it.each([
    ["initial frame", true, "pending"],
    ["correction frame", false, "pending"],
    ["correction frame", true, "pending"],
    ["correction completion", true, "pending"],
    ["correction frame", true, "failed"],
    ["correction frame", true, "completed"],
] as const)("rechecks a queued %s during refresh (selection survives=%s, read=%s)", async (phase, survives, stateAtCallback) => {
    window.history.replaceState(null, "", "#L2")
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const queued = Promise.withResolvers<FrameRequestCallback>()
    const holdNextFrame = () => vi.spyOn(window, "requestAnimationFrame")
        .mockImplementationOnce((callback) => { queued.resolve(callback); return 1 })
    const initialFrame = phase === "initial frame" ? holdNextFrame() : null
    renderViewer("COMPLETED", client)
    await loadedLines(20)

    let runQueued: () => void
    if (initialFrame) {
        const callback = await queued.promise
        initialFrame.mockRestore()
        runQueued = () => callback(0)
    } else {
        await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 1, align: "start" }))
        if (phase === "correction frame") {
            const frame = holdNextFrame()
            await rangeChanged(0, 19)
            const callback = await queued.promise
            frame.mockRestore()
            runQueued = () => callback(0)
        } else {
            await rangeChanged(0, 19)
            await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1))
            runQueued = (mocks.scrollIntoView.mock.calls[0][0] as { done: () => void }).done
        }
    }

    const initialScrolls = phase === "initial frame" ? 0 : 1
    const corrections = phase === "correction completion" ? 1 : 0
    const pending = Promise.withResolvers<typeof newerPage>()
    mocks.fetchApiJson.mockReturnValueOnce(pending.promise)
    const queryKey = queryKeys.job.logs("w1", "j1", "COMPLETED")
    const originalReadCount = client.getQueryState(queryKey)?.dataUpdateCount
    const refreshed = {
        ...newerPage,
        logs: survives ? [...newerPage.logs, log(20, "refreshed")] : [log(41, "refreshed"), ...newerPage.logs],
    }
    const settled = Promise.withResolvers<void>()
    const unsubscribe = client.getQueryCache().subscribe((event) => {
        if (event.type === "updated" && event.query.queryKey[0] === "job-logs" &&
            (event.action.type === "success" || event.action.type === "error")) settled.resolve()
    })
    try {
        await act(async () => {
            if (phase === "initial frame") void client.refetchQueries({ queryKey, exact: true })
            else fireEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
            expect(client.getQueryState(queryKey)?.fetchStatus).toBe("fetching")
            if (stateAtCallback !== "pending") {
                if (stateAtCallback === "failed") pending.reject(new Error("refresh failed"))
                else pending.resolve(refreshed)
                await settled.promise
                expect(client.getQueryState(queryKey)).toMatchObject({
                    fetchStatus: "idle",
                    status: stateAtCallback === "failed" ? "error" : "success",
                    dataUpdateCount: originalReadCount! + (stateAtCallback === "failed" ? 0 : 1),
                })
                if (stateAtCallback === "failed") expect(screen.queryByText("refresh failed")).toBeNull()
            }
            runQueued()
        })
    } finally {
        unsubscribe()
    }
    expect(mocks.scrollToIndex).toHaveBeenCalledTimes(initialScrolls)
    expect(mocks.scrollIntoView).toHaveBeenCalledTimes(corrections)

    if (stateAtCallback === "failed") {
        await screen.findByText("refresh failed")
        mocks.fetchApiJson.mockResolvedValueOnce(refreshed)
        await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
    } else if (stateAtCallback === "pending") {
        await act(async () => { pending.resolve(refreshed) })
    }
    await screen.findByText(survives ? "refreshed 20" : "refreshed 41")
    expect(fragment()).toBe(survives ? "#L2" : "")
    if (survives) {
        await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledTimes(initialScrolls + 1))
        await rangeChanged(0, 20)
        await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(corrections + 1))
    } else {
        await flushFrame()
        expect(mocks.scrollToIndex).toHaveBeenCalledTimes(initialScrolls)
    }
})

it("drops a rendered-range correction after a refresh expires its selection", async () => {
    window.history.replaceState(null, "", "#L2")
    renderViewer()
    await loadedLines(20)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 1, align: "start" }))

    mocks.fetchApiJson.mockResolvedValueOnce({
        ...newerPage,
        logs: [log(41, "refreshed"), ...newerPage.logs.slice(0, -1)],
    })
    await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
    await screen.findByText("refreshed 41")
    expect(fragment()).toBe("")
    expect(isSelected(2)).toBe(false)

    await rangeChanged(0, 19)
    await flushFrame()
    expect(mocks.scrollIntoView).not.toHaveBeenCalled()
})

it("does not mark a replaced selection as scrolled when its correction lands late", async () => {
    window.location.hash = "#L30"

    renderViewer()
    await loadedLines(20)
    await loadedLines(40)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledTimes(1))
    await rangeChanged(25, 39)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1))
    const staleDone = (mocks.scrollIntoView.mock.calls[0][0] as { done: () => void }).done

    // Move to another line and correct it, then let the first correction finish.
    await act(async () => {
        setFragment("#L35")
    })
    await rangeChanged(34, 39)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(2))
    await act(async () => {
        staleDone()
    })

    // Line 30 was never confirmed as scrolled, so returning to it scrolls again
    // instead of trusting a correction that belonged to an abandoned selection.
    await act(async () => {
        setFragment("#L30")
    })
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledTimes(3))
    expect(mocks.scrollToIndex).toHaveBeenLastCalledWith({ index: 29, align: "start" })
})

it("tracks selection changes made through the address fragment", async () => {
    renderViewer()
    await loadedLines(20)

    await act(async () => {
        fireEvent.click(rowButton(3))
    })
    expect(fragment()).toBe("#L3")
    expect(isSelected(3)).toBe(true)
    expect(isSelected(4)).toBe(false)

    // Back/forward navigation re-syncs the selection from the fragment.
    await act(async () => {
        setFragment("#L5-L7")
    })
    expect([5, 6, 7].map(isSelected)).toEqual([true, true, true])
    expect(isSelected(3)).toBe(false)

    await act(async () => {
        setFragment("#L2")
    })
    expect(isSelected(2)).toBe(true)
    expect(isSelected(5)).toBe(false)

    // A fragment that is not a selection clears the highlight.
    await act(async () => {
        setFragment("")
    })
    expect(visibleLines().some(isSelected)).toBe(false)
})

it.each(["#L0", "#L9007199254740992"])("rejects invalid address selection %s before the next range gesture", async (hash) => {
    renderViewer()
    await loadedLines(20)
    await clickLine(6)
    expect(isSelected(6)).toBe(true)

    await act(async () => {
        setFragment(hash)
    })
    expect(visibleLines().some(isSelected)).toBe(false)

    await clickLine(4, true)
    expect(fragment()).toBe("#L4")
    expect(isSelected(4)).toBe(true)
    expect(isSelected(6)).toBe(false)
})

it("selects and extends a range from row clicks while ignoring drags and line menus", async () => {
    const user = userEvent.setup()
    renderViewer()
    await loadedLines(20)

    await clickLine(2)
    expect(fragment()).toBe("#L2")

    await clickLine(4, true)
    expect(fragment()).toBe("#L2-L4")
    expect([2, 3, 4].map(isSelected)).toEqual([true, true, true])

    // The anchor stays on the first line, so a later shift-click widens the
    // same range instead of restarting it.
    await clickLine(6, true)
    expect(fragment()).toBe("#L2-L6")
    expect([2, 3, 4, 5, 6].map(isSelected)).toEqual([true, true, true, true, true])

    // A click that follows a drag is text selection, not a range change.
    const dragButton = rowButton(8)
    await act(async () => {
        fireEvent.pointerDown(dragButton, { clientX: 10, clientY: 10, button: 0 })
        fireEvent.pointerMove(dragButton, { clientX: 60, clientY: 40 })
        fireEvent.pointerUp(dragButton, { clientX: 60, clientY: 40, button: 0 })
        fireEvent.click(dragButton, { detail: 1 })
    })
    expect(fragment()).toBe("#L2-L6")

    // The per-line actions live in the gutter beside the row button, so
    // opening a row's menu is not a selection gesture.
    await user.click(row(9).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
    expect(await screen.findByRole("menu")).toBeTruthy()
    expect(screen.getByRole("menuitem", { name: /Copy line/ })).toBeTruthy()
    expect(fragment()).toBe("#L2-L6")
    expect([2, 3, 4, 5, 6].map(isSelected)).toEqual([true, true, true, true, true])

    await user.keyboard("{Escape}")
    await waitFor(() => expect(screen.queryByRole("menu")).toBeNull())

    await clickLine(11)
    expect(fragment()).toBe("#L11")
    expect([2, 3, 4, 5, 6].map(isSelected)).toEqual([false, false, false, false, false])
    expect(isSelected(11)).toBe(true)
})

it("tells a drag apart from a click and drops the text selection while extending", async () => {
    renderViewer()
    await loadedLines(20)
    const pressedLine = rowButton(5)

    // A press that never travels the drag threshold is still a click.
    await act(async () => {
        fireEvent.pointerDown(pressedLine, { clientX: 30, clientY: 30, button: 0 })
        fireEvent.pointerMove(pressedLine, { clientX: 32, clientY: 31 })
    })
    await clickLine(5)
    expect(fragment()).toBe("#L5")

    // Selecting a range by keyboard-and-pointer means shift-clicking, which must
    // not leave the browser's own text selection highlighting the row as well.
    selectRowText(4)
    expect(selectionRangeCount()).toBe(1)

    await act(async () => {
        // dispatchEvent reports false when a handler cancelled the press.
        expect(fireEvent.pointerDown(rowButton(7), { clientX: 30, clientY: 30, shiftKey: true, button: 0 })).toBe(false)
    })
    expect(selectionRangeCount()).toBe(0)

    await clickLine(7, true)
    expect(fragment()).toBe("#L5-L7")
    expect([5, 6, 7].map(isSelected)).toEqual([true, true, true])
})

it("keeps a selection through a pointer move that has no press behind it", async () => {
    renderViewer()
    await loadedLines(20)

    // A pointer travelling over the log without a button held is not a drag, so
    // it neither claims the selection nor records a gesture the next click
    // would mistake for one. With no press recorded there is no drag to measure,
    // and the handler must not reach for one.
    await clickLine(3)
    expect(fragment()).toBe("#L3")

    expect(await windowErrorsWhile(() => {
        fireEvent.pointerMove(rowButton(3), { clientX: 300, clientY: 40 })
        fireEvent.pointerMove(rowButton(7), { clientX: 300, clientY: 40 })
    })).toEqual([])
    expect(fragment()).toBe("#L3")
    expect(isSelected(3)).toBe(true)

    await clickLine(7)
    expect(fragment()).toBe("#L7")
    expect(isSelected(7)).toBe(true)
})

it("preserves selection through a canceled drag and accepts the next click", async () => {
    const user = userEvent.setup()
    renderViewer()
    await loadedLines(20)
    await clickLine(2)

    // The platform takes over the drag; cancellation itself must not select a row.
    const interrupted = rowButton(4)
    await act(async () => {
        fireEvent.pointerDown(interrupted, { clientX: 10, clientY: 10, button: 0 })
        fireEvent.pointerMove(interrupted, { clientX: 60, clientY: 40 })
        fireEvent.pointerCancel(interrupted)
    })

    expect(fragment()).toBe("#L2")
    expect(isSelected(2)).toBe(true)
    expect(isSelected(4)).toBe(false)

    await user.click(interrupted)

    expect(fragment()).toBe("#L4")
    expect(isSelected(4)).toBe(true)
    expect(isSelected(2)).toBe(false)
})

it("selects a line after a press that is not the primary button", async () => {
    renderViewer()
    await loadedLines(20)

    // Only a shift+primary press starts a range gesture, so this one has to leave
    // a text selection the reader made themselves alone.
    selectRowText(4)
    expect(selectionRangeCount()).toBe(1)

    await act(async () => {
        fireEvent.pointerDown(rowButton(3), { clientX: 12, clientY: 40, shiftKey: true, button: 1 })
    })
    expect(selectionRangeCount()).toBe(1)

    await clickLine(3)
    expect(fragment()).toBe("#L3")
    expect(isSelected(3)).toBe(true)
})

it.each(["{Enter}", " "])("selects a line with %j after a completed right-button drag", async (key) => {
    const user = userEvent.setup()
    renderViewer()
    await loadedLines(20)
    const button = rowButton(5)

    await act(async () => {
        fireEvent.pointerDown(button, { clientX: 12, clientY: 40, button: 2, buttons: 2 })
        fireEvent.pointerMove(button, { clientX: 40, clientY: 60, button: 2, buttons: 2 })
        fireEvent.pointerUp(button, { clientX: 40, clientY: 60, button: 2, buttons: 0 })
        button.focus()
    })

    await user.keyboard(key)
    expect(fragment()).toBe("#L5")
    expect(isSelected(5)).toBe(true)
})

it("drops the selection and applies the debounced query when the search box changes", async () => {
    // Fake timers are scoped to this test: the 500ms settle is driven by the
    // clock instead of by how long the machine happened to take. `shouldAdvanceTime`
    // lets the clock tick with real time, so the polling helpers still work while
    // `settle` moves it deliberately. Nothing else here installs a clock, and
    // `afterEach` restores the real one.
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
        const settle = async (ms: number) => {
            await act(async () => {
                await vi.advanceTimersByTimeAsync(ms)
            })
        }

        renderViewer()
        await loadedLines(20)

        // An input that never changes must not re-query the viewer: the debounce
        // timer fires and finds the input already equal to the applied query. The
        // wait clears the 500ms settle the viewer declares inline, so this fails
        // against the debounce rather than against a copy of its number.
        await settle(DEBOUNCE_SETTLE_MS)
        expect(mocks.push).not.toHaveBeenCalled()

        await act(async () => {
            fireEvent.click(rowButton(4))
        })
        expect(fragment()).toBe("#L4")

        const searchInput = screen.getByPlaceholderText("Search logs... (Ctrl+F)")
        await act(async () => {
            fireEvent.change(searchInput, { target: { value: "boom" } })
        })

        // Editing the query invalidates the line selection immediately.
        expect(fragment()).toBe("")
        expect(isSelected(4)).toBe(false)

        // The query is not sent on the keystroke. Halfway through the settle window
        // nothing has been pushed yet, which is the part a "waited 600ms" assertion
        // on its own cannot tell apart from an immediate push.
        await settle(BEFORE_DEBOUNCE_SETTLE_MS)
        expect(mocks.push).not.toHaveBeenCalled()

        // Past the window the query goes, and the viewer switches to the search
        // dataset.
        await settle(DEBOUNCE_SETTLE_MS)
        expect(mocks.push).toHaveBeenCalledWith("/workflows/w1/jobs/j1?q=boom")
        expect(mocks.push).toHaveBeenCalledTimes(1)
        await loadedLines(40)

        // A settled query is not sent again just because time passed.
        await settle(DEBOUNCE_SETTLE_MS)
        expect(mocks.push).toHaveBeenCalledTimes(1)

        // Clearing the box returns the viewer to the unfiltered dataset.
        await act(async () => {
            fireEvent.change(searchInput, { target: { value: "" } })
        })
        await settle(DEBOUNCE_SETTLE_MS)
        expect(mocks.push).toHaveBeenLastCalledWith("/workflows/w1/jobs/j1")
        await loadedLines(20)
    } finally {
        vi.useRealTimers()
    }
})

it("focuses the search box with the keyboard shortcut and releases it with escape", async () => {
    renderViewer()
    await loadedLines(20)
    const searchInput = screen.getByPlaceholderText("Search logs... (Ctrl+F)")
    expect(document.activeElement).not.toBe(searchInput)

    await act(async () => {
        window.dispatchEvent(new KeyboardEvent("keydown", { key: "f", ctrlKey: true, cancelable: true }))
    })
    expect(document.activeElement).toBe(searchInput)

    await act(async () => {
        window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", cancelable: true }))
    })
    expect(document.activeElement).not.toBe(searchInput)
})

it("switches the dataset when the log level filter changes and drops the selection", async () => {
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("stream=stderr")) {
            return {
                id: "j1",
                workflow_id: "w1",
                logs: [{ ...log(9, "stderr"), stream: "stderr" }, { ...log(8, "stderr"), stream: "stderr" }],
            }
        }
        if (url.includes("/logs/search")) return searchPage
        if (url.includes("/logs")) return newerPage
        return workflow
    })

    renderViewer()
    await loadedLines(20)
    await act(async () => {
        fireEvent.click(rowButton(2))
    })
    expect(fragment()).toBe("#L2")

    await act(async () => {
        fireEvent.click(screen.getByLabelText("Filter logs"))
    })
    await act(async () => {
        fireEvent.click(await screen.findByLabelText("stderr"))
    })

    await waitFor(() => expect(mocks.push).toHaveBeenCalledWith("/workflows/w1/jobs/j1?stream=stderr"))
    await waitFor(() => expect(visibleLines()).toHaveLength(2))
    expect(screen.getByText("stderr 9")).toBeTruthy()
    expect(fragment()).toBe("")
    expect(pageRequests()).toHaveLength(0)

    // Choosing "all" again drops the filter from the address.
    await act(async () => {
        fireEvent.click(screen.getByLabelText("Filter logs"))
    })
    await act(async () => {
        fireEvent.click(await screen.findByLabelText("All"))
    })
    await waitFor(() => expect(mocks.push).toHaveBeenCalledWith("/workflows/w1/jobs/j1"))
    await waitFor(() => expect(visibleLines()).toHaveLength(20))
})

it("preserves selection and requests when reselecting the active log filter", async () => {
    // Radix suppresses onValueChange for the already-selected radio.
    const user = userEvent.setup()
    renderViewer()
    await loadedLines(20)
    await clickLine(2)
    const requestCount = mocks.fetchApiJson.mock.calls.length
    mocks.push.mockClear()
    mocks.replace.mockClear()

    await user.click(screen.getByLabelText("Filter logs"))
    const activeFilter = await screen.findByLabelText("All")
    expect(activeFilter.getAttribute("aria-checked")).toBe("true")
    await user.click(activeFilter)

    expect(fragment()).toBe("#L2")
    expect(isSelected(2)).toBe(true)
    expect(mocks.push).not.toHaveBeenCalled()
    expect(mocks.replace).not.toHaveBeenCalled()
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(requestCount)
})

it("downloads the retained logs from the download popover", async () => {
    mocks.fetchApi.mockImplementation(async () => (new Response('{"type":"complete"}\n', { headers: { "Content-Type": "application/x-ndjson" } })))
    renderViewer()
    await loadedLines(20)

    await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: /Download/ }))
    })
    await act(async () => {
        fireEvent.change(await screen.findByLabelText("File name"), { target: { value: "run-42.txt" } })
    })
    const jsonlOption = await screen.findByLabelText("jsonl")
    await act(async () => {
        fireEvent.click(jsonlOption)
    })
    expect(jsonlOption.getAttribute("aria-checked")).toBe("true")

    await act(async () => {
        fireEvent.click(screen.getAllByRole("button", { name: /^Download$/ })[1])
    })

    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledWith(
        `${apiEndpoints.workflows.jobs.rawLogs("w1", "j1")}`,
        "failed to download logs",
        { signal: expect.any(AbortSignal) },
    ))
    expect((mocks.anchorClick.mock.instances.at(-1) as HTMLAnchorElement).download).toBe("run-42.jsonl")
    expect(mocks.toast.success).toHaveBeenCalledWith("Logs downloaded")
})

it("reports a download in flight in both the trigger and the action", async () => {
    let releaseDownload: (() => void) | null = null
    mocks.fetchApi.mockImplementation(() => new Promise((resolve) => {
        releaseDownload = () => resolve(new Response('{"type":"complete"}\n', { headers: { "Content-Type": "application/x-ndjson" } }))
    }))
    renderViewer()
    await loadedLines(20)

    await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: /Download/ }))
    })
    await act(async () => {
        fireEvent.change(await screen.findByLabelText("File name"), { target: { value: "slow.txt" } })
    })
    await act(async () => {
        fireEvent.click(screen.getAllByRole("button", { name: /^Download$/ })[1])
    })

    // While the request is outstanding, both download buttons show the wait and
    // refuse a second click, so a slow download cannot be queued twice.
    const downloadButtons = () => screen.getAllByRole("button", { name: /^Download$/ }) as HTMLButtonElement[]
    await waitFor(() => expect(downloadButtons().every((button) => button.disabled)).toBe(true))
    // The spin utility comes from this view's own markup, so this does not depend
    // on which icon library renders the spinner. The buttons are re-read rather
    // than captured, so a rerender that replaced the nodes cannot hide a change.
    expect(downloadButtons().map((button) => Boolean(button.querySelector(".animate-spin")))).toEqual([true, true])
    expect(screen.getByLabelText("File name")).toHaveProperty("disabled", true)
    expect(mocks.fetchApi).toHaveBeenCalledTimes(1)

    // Clicking again while the first download is outstanding really does nothing:
    // the disabled attribute is the whole mechanism, so this has to fire the click
    // to show it is not merely present.
    await act(async () => {
        downloadButtons()[1].click()
    })
    expect(mocks.fetchApi).toHaveBeenCalledTimes(1)

    // Finishing the download closes the popover and reports success.
    await act(async () => {
        releaseDownload?.()
    })
    await waitFor(() => expect(mocks.toast.success).toHaveBeenCalledWith("Logs downloaded"))
    await waitFor(() => expect(screen.queryByLabelText("File name")).toBeNull())
    expect((mocks.anchorClick.mock.instances.at(-1) as HTMLAnchorElement).download).toBe("slow.txt")
})

it("keeps json rendering available only while the job has logs", async () => {
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("/logs/search")) return searchPage
        if (url.includes("/logs")) return { ...newerPage, logs: [], cursor: undefined }
        return workflow
    })

    // An unmapped status, including one naming an Object.prototype
    // member, falls back to the default empty-logs message.
    renderViewer("constructor")
    await waitFor(() => expect(screen.getByText("This job did not produce any logs")).toBeTruthy())
    expect(screen.getByRole("switch")).toHaveProperty("disabled", true)
})

it("reports a failed clipboard write without changing the selection", async () => {
    const user = userEvent.setup()
    Object.defineProperty(navigator, "clipboard", {
        configurable: true,
        value: { writeText: async () => { throw new Error("clipboard blocked") } },
    })

    renderViewer()
    await loadedLines(20)
    await act(async () => {
        fireEvent.click(rowButton(3))
    })
    expect(fragment()).toBe("#L3")

    await user.click(row(3).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
    await user.click(await screen.findByRole("menuitem", { name: /Copy line/ }))

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("Failed to copy log lines"))
    expect(fragment()).toBe("#L3")
    expect(isSelected(3)).toBe(true)
})

it("switches between raw and parsed JSON rendering through the address parameter", async () => {
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("/logs/search")) return searchPage
        if (url.includes("/logs")) {
            return {
                id: "j1",
                workflow_id: "w1",
                logs: [
                    { ...log(2, "raw"), message: '{"level":"info","count":2}' },
                    { ...log(1, "raw"), message: "plain text" },
                ],
            }
        }
        return workflow
    })

    renderViewer()
    await loadedLines(2)
    expect(row(1).textContent).toBe('{"level":"info","count":2}')

    const jsonSwitch = screen.getByRole("switch")
    await act(async () => {
        fireEvent.click(jsonSwitch)
    })

    expect(mocks.replace).toHaveBeenCalledWith("/workflows/w1/jobs/j1?json=true", { scroll: false })
    await waitFor(() => expect(row(1).textContent).toContain('"level": "info"'))
    expect(row(2).textContent).toBe("plain text")
})

it("keeps the selected line in the address when parsed JSON rendering is switched off", async () => {
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("/logs/search")) return searchPage
        if (url.includes("/logs")) {
            return {
                id: "j1",
                workflow_id: "w1",
                logs: [
                    { ...log(2, "raw"), message: '{"level":"info","count":2}' },
                    { ...log(1, "raw"), message: "plain text" },
                ],
            }
        }
        return workflow
    })
    mocks.search = "json=true"
    window.location.hash = "#L2"

    renderViewer()
    await loadedLines(2)
    expect(screen.getByRole("switch").getAttribute("aria-checked")).toBe("true")
    expect(row(1).textContent).toContain('"level": "info"')

    await act(async () => {
        fireEvent.click(screen.getByRole("switch"))
    })

    // Switching off drops only the parse flag: the selection fragment survives,
    // because it is part of the same shareable address.
    expect(mocks.replace).toHaveBeenCalledWith("/workflows/w1/jobs/j1#L2", { scroll: false })
    expect(mocks.search).toBe("")
    await waitFor(() => expect(row(1).textContent).toBe('{"level":"info","count":2}'))
    expect(isSelected(2)).toBe(true)
    expect(fragment()).toBe("#L2")
})

it("copies the selected lines and the shareable permalink from the line menu", async () => {
    // userEvent.setup() also installs the async clipboard stub jsdom lacks.
    const user = userEvent.setup()
    renderViewer()
    await loadedLines(20)

    const openLineMenu = async (lineNumber: number) => {
        await user.click(row(lineNumber).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
        return screen.findByRole("menu")
    }
    const copiedText = () => navigator.clipboard.readText()

    await clickLine(2)
    await clickLine(4, true)
    expect(fragment()).toBe("#L2-L4")

    // The line menu of the top selected line acts on the whole range.
    await openLineMenu(2)
    await user.click(await screen.findByRole("menuitem", { name: /Copy lines/ }))
    await waitFor(async () => expect(await copiedText()).toBe("retained 39\nretained 38\nretained 37"))
    expect(mocks.toast.success).toHaveBeenCalledWith("Log lines copied")

    await openLineMenu(2)
    await user.click(await screen.findByRole("menuitem", { name: /Copy permalink/ }))
    await waitFor(async () => expect(await copiedText()).toBe(`${window.location.origin}/workflows/w1/jobs/j1#L2-L4`))
    expect(mocks.toast.success).toHaveBeenCalledWith("Log permalink copied")
})

it("copies one unselected line and its own permalink", async () => {
    const user = userEvent.setup()
    renderViewer()
    await loadedLines(20)
    const copiedText = () => navigator.clipboard.readText()

    // With no range selected, the line menu of a row acts on that row alone.
    await user.click(row(6).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
    await user.click(await screen.findByRole("menuitem", { name: /Copy line/ }))

    await waitFor(async () => expect(await copiedText()).toBe("retained 35"))
    expect(mocks.toast.success).toHaveBeenCalledWith("Log line copied")
    expect(fragment()).toBe("")

    // The permalink of a single line also selects that line in the address.
    await user.click(row(6).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
    await user.click(await screen.findByRole("menuitem", { name: /Copy permalink/ }))

    await waitFor(async () => expect(await copiedText()).toBe(`${window.location.origin}/workflows/w1/jobs/j1#L6`))
    expect(mocks.toast.success).toHaveBeenCalledWith("Log permalink copied")
    expect(fragment()).toBe("#L6")
    expect(isSelected(6)).toBe(true)
})

it("reports a refused permalink copy and keeps the line it linked to", async () => {
    const user = userEvent.setup()
    Object.defineProperty(navigator, "clipboard", {
        configurable: true,
        value: { writeText: async () => { throw new Error("clipboard blocked") } },
    })

    renderViewer()
    await loadedLines(20)
    expect(fragment()).toBe("")

    await user.click(row(8).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
    await user.click(await screen.findByRole("menuitem", { name: /Copy permalink/ }))

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("Failed to copy log permalink"))
    expect(mocks.toast.success).not.toHaveBeenCalled()
    // Only the clipboard refused: the line the permalink pointed at stays
    // selected, so the user can still see and share it by hand.
    expect(fragment()).toBe("#L8")
    expect(isSelected(8)).toBe(true)
})

it("requests at most one page while a deep-linked page is still in flight", async () => {
    let releasePage: (() => void) | null = null
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("cursor=page-2")) {
            await new Promise<void>((resolve) => {
                releasePage = resolve
            })
            return olderPage
        }
        if (url.includes("/logs/search")) return searchPage
        if (url.includes("/logs")) return newerPage
        return workflow
    })
    window.location.hash = "#L30"

    renderViewer()
    await loadedLines(20)
    await waitFor(() => expect(pageRequests()).toHaveLength(1))

    // A second deep link arriving while that page request is still outstanding
    // re-runs the selection effect with a new selection, and must not ask for a
    // second page.
    await act(async () => {
        setFragment("#L35")
    })
    expect(fragment()).toBe("#L35")
    expect(pageRequests()).toHaveLength(1)

    await act(async () => {
        releasePage?.()
    })
    await loadedLines(40)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 34, align: "start" }))
    expect(pageRequests()).toHaveLength(1)
})

const pageRequests = () =>
    mocks.fetchApiJson.mock.calls.map(([url]) => url as string).filter((url) => url.includes("cursor="))

function setFragment(hash: string) {
    window.history.replaceState(window.history.state, "", `${window.location.pathname}${window.location.search}${hash}`)
    window.dispatchEvent(new HashChangeEvent("hashchange"))
}

function installDomStubs() {
    if (!("ResizeObserver" in globalThis)) {
        class ResizeObserverStub {
            observe() {}
            unobserve() {}
            disconnect() {}
        }
        vi.stubGlobal("ResizeObserver", ResizeObserverStub)
    }
    if (!Element.prototype.hasPointerCapture) {
        Element.prototype.hasPointerCapture = () => false
        Element.prototype.setPointerCapture = () => {}
        Element.prototype.releasePointerCapture = () => {}
    }
    if (!Element.prototype.scrollIntoView) {
        Element.prototype.scrollIntoView = () => {}
    }
    if (!window.matchMedia) {
        vi.stubGlobal("matchMedia", (query: string) => ({
            matches: false,
            media: query,
            onchange: null,
            addEventListener: () => {},
            removeEventListener: () => {},
            addListener: () => {},
            removeListener: () => {},
            dispatchEvent: () => false,
        }))
    }
}

/** Puts the shared prototype back the way this file found it. */
function restoreDomStubs() {
    pointerCaptureMembers.forEach((member, index) => {
        const original = originalPointerCaptureDescriptors[index]
        if (original) {
            Object.defineProperty(Element.prototype, member, original)
        } else {
            Reflect.deleteProperty(Element.prototype, member)
        }
    })
}

it("preserves a pending search while an older navigation settles", async () => {
    renderViewer()
    await loadedLines(20)
    mocks.push.mockImplementation(() => {})
    const input = screen.getByPlaceholderText("Search logs... (Ctrl+F)") as HTMLInputElement
    fireEvent.change(input, { target: { value: "new query" } })
    await waitFor(() => expect(mocks.push).toHaveBeenLastCalledWith("/workflows/w1/jobs/j1?q=new+query"))
    await act(async () => {
        mocks.search = "q=older"
        mocks.notify?.()
    })
    expect(input.value).toBe("new query")
    await act(async () => {
        mocks.search = "q=new+query"
        mocks.notify?.()
    })
    expect(input.value).toBe("new query")
    await act(async () => {
        mocks.search = "q=external"
        mocks.notify?.()
    })
    expect(input.value).toBe("external")
})

it("refreshes the active search from the log viewer control", async () => {
    mocks.search = "q=timeout&stream=stderr"
    renderViewer()
    expect(await screen.findByText("hit 40")).toBeTruthy()
    mocks.fetchApiJson.mockResolvedValueOnce({
        ...searchPage,
        logs: [log(41, "late match")],
    })

    await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
    expect(await screen.findByText("late match 41")).toBeTruthy()
    expect(screen.queryByText("hit 40")).toBeNull()
    expect(mocks.fetchApiJson.mock.calls.at(-1)?.[0]).toBe("/workflows/w1/jobs/j1/logs/search?q=timeout&stream=stderr")
})

it.each([
    [true, null],
    [false, null],
    [true, "#details"],
    [true, "?stream=stderr#L2-L3"],
] as const)("keeps selection and copy tied to the same events after refresh (shifted=%s, destination=%s)", async (shifted, destination) => {
    const user = userEvent.setup()
    renderViewer()
    await loadedLines(20)
    await clickLine(2)
    await clickLine(3, true)
    expect(fragment()).toBe("#L2-L3")

    const refresh = Promise.withResolvers<typeof newerPage>()
    mocks.fetchApiJson.mockReturnValueOnce(refresh.promise)
    await user.click(screen.getByRole("button", { name: "Refresh logs" }))
    if (destination) window.history.replaceState(window.history.state, "", destination)
    await act(async () => {
        refresh.resolve({
            ...newerPage,
            logs: shifted
                ? [log(41, "refreshed"), ...newerPage.logs.slice(0, -1)]
                : [...newerPage.logs.slice(0, -1), log(21, "refreshed")],
        })
    })
    expect(await screen.findByText(shifted ? "refreshed 41" : "refreshed 21")).toBeTruthy()

    expect(fragment()).toBe(destination?.slice(destination.indexOf("#")) ?? (shifted ? "" : "#L2-L3"))
    expect(isSelected(2)).toBe(!shifted)
    expect(isSelected(3)).toBe(!shifted)
    await user.click(row(2).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
    await user.click(await screen.findByRole("menuitem", { name: shifted ? "Copy line" : /Copy lines/ }))
    expect(await navigator.clipboard.readText()).toBe(shifted ? "retained 40" : "retained 39\nretained 38")
})

it.each(["mount", "offline mount", "Back to a cached filter", "failed refresh and manual retry"])(
    "resolves a reopened permalink against refreshed logs after %s",
    async (navigation) => {
        const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
        client.setQueryData(queryKeys.workflow.detail("w1"), workflow)
        const back = navigation === "Back to a cached filter"
        const offline = navigation === "offline mount"
        const cachedPage = back ? searchPage : newerPage
        const key = back ? queryKeys.job.logSearch("w1", "j1", "COMPLETED", "timeout", "stderr")
            : queryKeys.job.logs("w1", "j1", "COMPLETED")
        client.setQueryData(key, { pages: [cachedPage], pageParams: [null] })
        const refresh = Promise.withResolvers<typeof cachedPage>()
        const readLogs = vi.fn().mockReturnValue(refresh.promise)
        const failsFirst = navigation === "failed refresh and manual retry"
        if (failsFirst) readLogs.mockRejectedValueOnce(new Error("log refresh failed"))
        const logUrl = back ? "/workflows/w1/jobs/j1/logs/search?q=timeout&stream=stderr"
            : "/workflows/w1/jobs/j1/logs"
        mocks.fetchApiJson.mockImplementation(async (url: string) => {
            if (url === logUrl) return readLogs()
            if (url.endsWith("/logs")) return newerPage
            return workflow
        })
        if (!back) window.history.replaceState(null, "", "#L2")
        if (offline) onlineManager.setOnline(false)
        try {
            renderViewer("COMPLETED", client)
            if (back) {
                await screen.findByText("retained 40")
                await act(async () => {
                    window.history.replaceState(null, "", "?q=timeout&stream=stderr#L2")
                    window.dispatchEvent(new PopStateEvent("popstate"))
                })
                await act(async () => {
                    mocks.search = window.location.search
                    mocks.notify?.()
                })
            }

            await screen.findByText(back ? "hit 39" : "retained 39")
            if (failsFirst) {
                await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("log refresh failed"))
            }
            const selectedWhileWaiting = row(2)?.hasAttribute("data-selected") ?? false
            if (failsFirst) {
                await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
                await waitFor(() => expect(readLogs).toHaveBeenCalledTimes(2))
            }
            if (offline) {
                expect(mocks.fetchApiJson.mock.calls.some(([url]) => url === logUrl)).toBe(false)
                act(() => onlineManager.setOnline(true))
            }
            await waitFor(() => expect(mocks.fetchApiJson.mock.calls.some(([url]) => url === logUrl)).toBe(true))
            await act(async () => {
                refresh.resolve({ ...cachedPage, logs: [log(41, "refreshed"), ...cachedPage.logs.slice(0, -1)] })
            })

            expect(await screen.findByText("refreshed 41")).toBeTruthy()
            expect(fragment()).toBe("#L2")
            expect(isSelected(2)).toBe(true)
            expect(row(2).textContent).toContain(back ? "hit 40" : "retained 40")
            expect(selectedWhileWaiting).toBe(false)
        } finally {
            if (offline) onlineManager.setOnline(true)
        }
    },
)

it.each([false, true])("keeps a running selection pending while terminal logs load (shifted=%s)", async (shifted) => {
    vi.stubGlobal("EventSource", class extends EventTarget { close() {} })
    const view = renderViewer("RUNNING")
    await loadedLines(20)
    await clickLine(2)
    expect(fragment()).toBe("#L2")

    const terminal = Promise.withResolvers<typeof newerPage>()
    mocks.fetchApiJson.mockReturnValueOnce(terminal.promise)
    view.setJobStatus("COMPLETED")
    await waitFor(() => expect(mocks.fetchApiJson.mock.calls.filter(([url]) => url.endsWith("/logs"))).toHaveLength(2))
    const fragmentDuringLoad = fragment()
    await act(async () => {
        terminal.resolve({
            ...newerPage,
            logs: shifted ? [log(41, "terminal"), ...newerPage.logs.slice(0, -1)] : newerPage.logs,
        })
    })
    await loadedLines(20)
    expect(fragment()).toBe(shifted ? "" : "#L2")
    expect(isSelected(2)).toBe(!shifted)
    expect(fragmentDuringLoad).toBe("#L2")
})

it.each(["retained", "missing"])("waits for a paused terminal read before resolving a live-only line (%s)", async (outcome) => {
    const source = new class extends EventTarget { close() {} }()
    vi.stubGlobal("EventSource", vi.fn(function () { return source }))
    const runningPage = { ...newerPage, cursor: undefined }
    mocks.fetchApiJson.mockImplementation(async (url: string) => url.endsWith("/logs") ? runningPage : workflow)
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const view = renderViewer("RUNNING", client)
    await loadedLines(20)
    await act(async () => {
        source.dispatchEvent(new MessageEvent("log", { data: JSON.stringify(log(20, "live")) }))
    })
    await screen.findByText("live 20")
    await act(async () => { setFragment("#L21") })
    expect(mocks.toast.warning).toHaveBeenCalledWith("Log line 21 is unavailable")
    mocks.toast.warning.mockClear()

    const terminalPage = Promise.withResolvers<typeof runningPage>()
    mocks.fetchApiJson.mockReturnValueOnce(terminalPage.promise)
    onlineManager.setOnline(false)
    try {
        view.setJobStatus("COMPLETED")
        const key = queryKeys.job.logs("w1", "j1", "COMPLETED")
        await waitFor(() => expect(client.getQueryState(key)?.fetchStatus).toBe("paused"))
        const prematureWarning = mocks.toast.warning.mock.calls.length
        const prematureEmpty = screen.queryByText("No logs available") !== null
        expect(fragment()).toBe("#L21")

        await act(async () => { onlineManager.setOnline(true) })
        await waitFor(() => expect(client.getQueryState(key)?.fetchStatus).toBe("fetching"))
        await act(async () => {
            terminalPage.resolve(outcome === "missing" ? runningPage : {
                ...runningPage,
                logs: [...runningPage.logs, log(20, "terminal")],
            })
        })
        await loadedLines(outcome === "missing" ? 20 : 21)

        expect({ prematureWarning, prematureEmpty }).toEqual({ prematureWarning: 0, prematureEmpty: false })
        if (outcome === "missing") {
            expect(mocks.toast.warning.mock.calls).toEqual([["Log line 21 is unavailable"]])
        } else {
            expect(mocks.toast.warning).not.toHaveBeenCalled()
            expect(isSelected(21)).toBe(true)
        }
    } finally {
        onlineManager.setOnline(true)
    }
})

it.each(["same", "shifted", "missing"])("reconciles a second-page selection after the job finishes (%s)", async (outcome) => {
    vi.stubGlobal("EventSource", class extends EventTarget { close() {} })
    const view = renderViewer("RUNNING")
    await loadedLines(20)
    await endReached()
    await loadedLines(40)
    await clickLine(25)
    expect(fragment()).toBe("#L25")
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 24, align: "start" }))
    await rangeChanged(20, 39)
    await waitFor(() => expect(mocks.scrollIntoView).toHaveBeenCalledTimes(1))
    await act(async () => {
        (mocks.scrollIntoView.mock.calls[0][0] as { done: () => void }).done()
    })
    mocks.scrollToIndex.mockClear()

    const terminalPage = Promise.withResolvers<typeof olderPage>()
    if (outcome === "missing") {
        mocks.fetchApiJson.mockResolvedValueOnce({ ...newerPage, cursor: undefined })
    } else {
        mocks.fetchApiJson.mockResolvedValueOnce(newerPage).mockReturnValueOnce(terminalPage.promise)
    }
    view.setJobStatus("COMPLETED")
    await loadedLines(20)

    if (outcome === "missing") {
        expect(fragment()).toBe("")
        expect(pageRequests()).toHaveLength(1)
        return
    }

    expect(fragment()).toBe("#L25")
    await waitFor(() => expect(pageRequests()).toHaveLength(2))
    await act(async () => {
        terminalPage.resolve({
            ...olderPage,
            logs: outcome === "shifted" ? [...olderPage.logs.slice(1), log(0, "terminal")] : olderPage.logs,
        })
    })
    await loadedLines(40)

    expect(fragment()).toBe(outcome === "same" ? "#L25" : "")
    expect(isSelected(25)).toBe(outcome === "same")
    expect(row(25).textContent).toContain(outcome === "same" ? "retained 16" : "retained 15")
    if (outcome === "same") {
        await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 24, align: "start" }))
    }
})

it.each(["COMPLETED", "QUEUED", ""])("keeps a multi-page permalink positional through retry from initial status %j", async (initialStatus) => {
    const firstPage = vi.fn()
        .mockResolvedValueOnce(newerPage)
        .mockResolvedValue({ ...newerPage, logs: [log(41, "indexed"), ...newerPage.logs.slice(0, -1)] })
    const nextPage = vi.fn()
        .mockRejectedValueOnce(new Error("older page failed"))
        .mockResolvedValue({ ...olderPage, logs: [log(21, "retained"), ...olderPage.logs.slice(0, -1)] })
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("cursor=page-2")) return nextPage()
        if (url.endsWith("/logs")) return firstPage()
        return workflow
    })
    window.history.replaceState(null, "", "#L19-L25")
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    client.setQueryData(queryKeys.workflow.detail("w1"), workflow)
    const view = renderViewer(initialStatus, client)
    if (initialStatus !== "COMPLETED") {
        expect(firstPage).not.toHaveBeenCalled()
        view.setJobStatus("COMPLETED")
    }

    await screen.findByText("older page failed")
    expect(fragment()).toBe("#L19-L25")
    await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
    await screen.findByText("indexed 41")

    expect(fragment()).toBe("#L19-L25")
    await loadedLines(40)
    expect(row(19).textContent).toContain("retained 23")
    expect(isSelected(19)).toBe(true)
    expect(isSelected(25)).toBe(true)
})

it.each([
    ["q=timeout", "timeout", "", true],
    ["stream=stderr", "", "stderr", false],
] as const)("rechecks a filtered selection before sharing after settlement (%s)", async (filters, search, stream, shifted) => {
    const user = userEvent.setup()
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    mocks.search = filters
    window.history.replaceState(null, "", `?${filters}`)
    const view = renderViewer("RUNNING", client)
    await screen.findByText("hit 40")
    await clickLine(2)
    expect(fragment()).toBe("#L2")

    client.setQueryData(queryKeys.job.logSearch("w1", "j1", "COMPLETED", search, stream), { pages: [searchPage], pageParams: [null] })
    const terminal = Promise.withResolvers<typeof searchPage>()
    mocks.fetchApiJson.mockReturnValueOnce(terminal.promise)
    view.setJobStatus("COMPLETED")
    await waitFor(() => expect(mocks.fetchApiJson.mock.calls.filter(([url]) => url.includes("/logs/search"))).toHaveLength(2))
    await user.click(row(2).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
    expect((await screen.findByRole("menuitem", { name: "Copy permalink" })).hasAttribute("data-disabled")).toBe(true)
    await user.keyboard("{Escape}")

    await act(async () => {
        terminal.resolve({
            ...searchPage,
            logs: shifted ? [log(41, "indexed"), ...searchPage.logs.slice(0, -1)] : searchPage.logs,
        })
    })
    await waitFor(() => expect(fragment()).toBe(shifted ? "" : "#L2"))
    expect(isSelected(2)).toBe(!shifted)
    await user.click(row(2).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
    expect((await screen.findByRole("menuitem", { name: "Copy permalink" })).hasAttribute("data-disabled")).toBe(false)
})

it("binds previously unavailable lines once a refresh fills an exhausted permalink range", async () => {
    const first = { ...newerPage, cursor: undefined }
    const complete = { ...first, logs: [...first.logs, ...olderPage.logs] }
    const reindexed = { ...complete, logs: [...first.logs, ...olderPage.logs.slice(1), log(0, "indexed")] }
    mocks.fetchApiJson.mockImplementation(async (url: string) => url.endsWith("/logs") ? first : workflow)
    window.history.replaceState(null, "", "#L19-L25")
    renderViewer()
    await waitFor(() => expect(mocks.toast.warning).toHaveBeenCalledWith("Some selected log lines are unavailable"))

    const refresh = () => userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
    mocks.fetchApiJson.mockResolvedValueOnce(complete)
    await refresh()
    await loadedLines(40)
    expect(isSelected(25)).toBe(true)

    mocks.fetchApiJson.mockResolvedValueOnce(reindexed)
    await refresh()
    await screen.findByText("indexed 0")
    expect(fragment()).toBe("")
    expect(isSelected(25)).toBe(false)
})

it("restores a permalink when history changes the pathname spelling before Next commits it", async () => {
    renderViewer()
    await loadedLines(20)

    await act(async () => {
        window.history.replaceState(null, "", "/workflows/w1/jobs/%6A1#L2")
        window.dispatchEvent(new PopStateEvent("popstate"))
    })
    await act(async () => {
        mocks.pathname = window.location.pathname
        mocks.notify?.()
    })

    expect(fragment()).toBe("#L2")
    expect(isSelected(2)).toBe(true)
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 1, align: "start" }))
})

it.each([
    ["prepend", true],
    ["prepend", false],
    ["inside range", true],
    ["inside range", false],
] as const)("resolves a range masked by an unconfirmed %s (cursor=%s)", async (arrival, cursor) => {
    const source = new class extends EventTarget { close() {} }()
    vi.stubGlobal("EventSource", vi.fn(function () { return source }))
    const first = {
        ...newerPage,
        logs: Array.from({ length: 20 }, (_, index) => log(60 - index * 2, "retained")),
        cursor: cursor ? "page-2" : undefined,
    }
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("cursor=page-2")) return olderPage
        if (url.endsWith("/logs")) return first
        return workflow
    })
    renderViewer("RUNNING")
    await loadedLines(20)
    const sequence = arrival === "prepend" ? 61 : 59
    await act(async () => {
        source.dispatchEvent(new MessageEvent("log", { data: JSON.stringify(log(sequence, "live")) }))
    })
    await loadedLines(21)
    const end = arrival === "prepend" ? 21 : 20
    await act(async () => { setFragment(`#L1-L${end}`) })

    if (cursor) {
        await loadedLines(41)
        expect(pageRequests()).toHaveLength(1)
        expect(isSelected(end)).toBe(true)
        await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 0, align: "start" }))
        expect(mocks.toast.warning).not.toHaveBeenCalled()
    } else {
        await waitFor(() => expect(mocks.toast.warning).toHaveBeenCalledWith("Some selected log lines are unavailable"))
        expect(pageRequests()).toHaveLength(0)
        expect(mocks.scrollToIndex).not.toHaveBeenCalled()
        await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
        await waitFor(() => expect(isSelected(end)).toBe(true))
        await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 0, align: "start" }))
        expect(mocks.toast.warning).toHaveBeenCalledTimes(1)
    }
})

it("keeps a reopened live-only line unselected until a successful log read", async () => {
    const source = new class extends EventTarget { close() {} }()
    vi.stubGlobal("EventSource", vi.fn(function () { return source }))
    renderViewer("RUNNING")
    await loadedLines(20)

    const prepend = async (sequence: number) => {
        await act(async () => {
            source.dispatchEvent(new MessageEvent("log", { data: JSON.stringify(log(sequence, "live")) }))
        })
        await screen.findByText(`live ${sequence}`)
    }
    const older = Promise.withResolvers<typeof olderPage>()
    mocks.fetchApiJson.mockReturnValueOnce(older.promise)
    await prepend(41)
    await act(async () => { setFragment("#L1") })
    expect(isSelected(1)).toBe(false)
    expect(document.getElementById("L1")).toBeNull()
    await flushFrame()
    expect(mocks.scrollToIndex).not.toHaveBeenCalled()

    await prepend(42)
    expect(fragment()).toBe("#L1")
    expect([1, 2].map(isSelected)).toEqual([false, false])

    await act(async () => { older.resolve(olderPage) })
    await waitFor(() => expect(isSelected(1)).toBe(true))
    await waitFor(() => expect(mocks.scrollToIndex).toHaveBeenCalledWith({ index: 0, align: "start" }))
    expect(row(1).textContent).toContain("live 42")

    await prepend(43)
    expect(fragment()).toBe("#L2")
    expect(isSelected(2)).toBe(true)
    expect(row(2).textContent).toContain("live 42")
})

it.each(["pending", "before arrival", "before arrival in one render", "after arrival"])("binds a live row only after a successful read sees it (%s)", async (completion) => {
    const source = new class extends EventTarget { close() {} }()
    vi.stubGlobal("EventSource", vi.fn(function () { return source }))
    const first = { ...newerPage, cursor: undefined }
    mocks.fetchApiJson.mockImplementation(async (url: string) => url.endsWith("/logs") ? first : workflow)
    window.history.replaceState(null, "", "#L20-L21")
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const key = queryKeys.job.logs("w1", "j1", "RUNNING")
    const view = renderViewer("RUNNING", client)
    await waitFor(() => expect(mocks.toast.warning).toHaveBeenCalledWith("Some selected log lines are unavailable"))
    expect(isSelected(20)).toBe(true)

    const originalRead = client.getQueryData(key)
    const refresh = Promise.withResolvers<typeof first>()
    mocks.fetchApiJson.mockReturnValueOnce(refresh.promise)
    await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
    const finishRefresh = async () => {
        await act(async () => { refresh.resolve(first) })
        await waitFor(() => expect(client.getQueryState(key)?.fetchStatus).toBe("idle"))
        expect(client.getQueryData(key)).toBe(originalRead)
        await flushFrame()
    }
    const deliver = () => source.dispatchEvent(new MessageEvent("log", { data: JSON.stringify(log(20, "live")) }))
    if (completion === "before arrival in one render") {
        const delivered = Promise.withResolvers<void>()
        const unsubscribe = client.getQueryCache().subscribe((event) => {
            if (event.type === "updated" && event.action.type === "success" && event.query.queryKey[0] === "job-logs") {
                deliver()
                delivered.resolve()
            }
        })
        try {
            await act(async () => {
                refresh.resolve(first)
                await delivered.promise
            })
        } finally {
            unsubscribe()
        }
        expect(client.getQueryData(key)).toBe(originalRead)
    } else {
        if (completion === "before arrival") await finishRefresh()
        await act(async () => { deliver() })
    }
    await screen.findByText("live 20")
    const bound = completion === "after arrival"
    if (bound) await finishRefresh()
    expect(isSelected(20)).toBe(true)
    expect(isSelected(21)).toBe(bound)

    mocks.fetchApiJson.mockResolvedValueOnce({ ...first, logs: [...first.logs, log(19, "terminal")] })
    view.setJobStatus("COMPLETED")
    await screen.findByText("terminal 19")
    refresh.resolve(first)

    expect(fragment()).toBe(bound ? "" : "#L20-L21")
    expect(isSelected(20)).toBe(!bound)
    expect(isSelected(21)).toBe(!bound)
})

it.each([
    ["click", "refresh"],
    ["click", "settlement"],
    ["permalink", "settlement"],
] as const)("keeps a %s Shift-click anchor through live prepends until %s changes positions", async (origin, completion) => {
    const source = new class extends EventTarget { close() {} }()
    vi.stubGlobal("EventSource", vi.fn(function () { return source }))
    if (origin === "permalink") window.history.replaceState(null, "", "#L4")
    const view = renderViewer("RUNNING")
    await loadedLines(20)
    if (origin === "click") await clickLine(4)
    await waitFor(() => expect(isSelected(4)).toBe(true))

    const deliver = async (sequence: number) => {
        await act(async () => {
            source.dispatchEvent(new MessageEvent("log", { data: JSON.stringify(log(sequence, "live")) }))
        })
        await screen.findByText(`live ${sequence}`)
    }

    await deliver(41)
    expect(fragment()).toBe("#L5")
    expect(isSelected(5)).toBe(true)
    expect(row(5).textContent).toContain("retained 37")

    await clickLine(2, true)
    expect(fragment()).toBe("#L2-L5")
    mocks.fetchApiJson.mockResolvedValueOnce({ ...newerPage, logs: [...newerPage.logs.slice(0, -1), log(21, "reread")] })
    await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
    await screen.findByText("reread 21")
    expect(fragment()).toBe("#L2-L5")

    await deliver(42)
    expect(fragment()).toBe("#L3-L6")
    expect([2, 3, 6, 7].map(isSelected)).toEqual([false, true, true, false])
    await clickLine(8, true)
    expect(fragment()).toBe("#L6-L8")

    if (completion === "refresh") {
        mocks.fetchApiJson.mockResolvedValueOnce({ ...newerPage, logs: [log(43, "indexed"), ...newerPage.logs] })
        await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }))
        await screen.findByText("indexed 43")
    } else {
        view.setJobStatus("COMPLETED")
        await loadedLines(20)
    }
    expect(fragment()).toBe("")
    expect(isSelected(6)).toBe(false)
})

it.each([/Copy line/, /Copy permalink/])("does not start %s from a menu left open at account retirement", async (menuItem) => {
    const user = userEvent.setup()
    const writeText = vi.spyOn(navigator.clipboard, "writeText")
    renderViewer()
    await loadedLines(20)
    await user.click(row(3).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
    const action = await screen.findByRole("menuitem", { name: menuItem })
    vi.spyOn(coordinator, "accountIsCurrent").mockReturnValue(false)
    await user.click(action)
    expect(writeText).not.toHaveBeenCalled()
    expect(fragment()).toBe("")
})

it.each([
    [/Copy line/, "resolve"],
    [/Copy line/, "reject"],
    [/Copy permalink/, "resolve"],
    [/Copy permalink/, "reject"],
] as const)("keeps %s %s feedback silent after peer signs out", async (menuItem, outcome) => {
    vi.resetModules()
    const { LogsViewer } = await import("./logs-viewer")
    const { AccountBoundary } = await import("@/features/auth/account-boundary")
    const { enableAccountCoordination } = await import("@/features/auth/account-coordination")
    vi.stubGlobal("isSecureContext", true)
    const locks = Object.getOwnPropertyDescriptor(navigator, "locks")
    Object.defineProperty(navigator, "locks", {
        configurable: true, value: { request: async (_key: string, _opts: unknown, run: () => unknown) => run() },
    })
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({ email: "first@example.test", notification_preference: "NONE" })))
    mocks.toast.dismiss.mockClear()
    const user = userEvent.setup()
    const write = Promise.withResolvers<void>()
    const clipboard = vi.fn(() => write.promise)
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: clipboard } })
    localStorage.setItem("chronoverse.account", JSON.stringify({ token: "clipboard-source", phase: "bootstrap-eligible" }))
    const stop = enableAccountCoordination()
    const page = render(<AccountBoundary><LogsViewer workflowId="w1" jobId="j1" jobStatus="COMPLETED" completedAt="2026-01-01T00:00:30Z" /></AccountBoundary>)
    try {
        await loadedLines(20)
        await clickLine(3)
        await user.click(row(3).querySelector('button[aria-label="Line options"]') as HTMLButtonElement)
        await user.click(await screen.findByRole("menuitem", { name: menuItem }))
        expect(clipboard).toHaveBeenCalledOnce()

        localStorage.setItem("chronoverse.account", JSON.stringify({ token: "peer-logout", phase: "signed-out" }))
        await act(async () => window.dispatchEvent(new StorageEvent("storage", { key: "chronoverse.account" })))
        expect(screen.getByText("You are signed out of this dashboard.")).toBeTruthy()
        expect(mocks.toast.dismiss).toHaveBeenCalledOnce()

        await act(async () => {
            if (outcome === "resolve") write.resolve()
            else write.reject(new Error("Clipboard unavailable"))
        })
        expect(mocks.toast.success).not.toHaveBeenCalled()
        expect(mocks.toast.error).not.toHaveBeenCalled()
    } finally {
        await act(async () => page.unmount())
        stop()
        if (locks) Object.defineProperty(navigator, "locks", locks)
        else Reflect.deleteProperty(navigator, "locks")
        localStorage.clear()
        sessionStorage.clear()
        delete document.documentElement.dataset.accountSuspended
    }
})

it.each([false, true])("rewrites the refreshed permalink only for the current account (peer sign-out: %s)", async (peerSignsOut) => {
    vi.resetModules()
    const { LogsViewer } = await import("./logs-viewer")
    const { AccountBoundary } = await import("@/features/auth/account-boundary")
    const { accountView, enableAccountCoordination } = await import("@/features/auth/account-coordination")
    const { useQueryClient } = await import("@tanstack/react-query")
    vi.stubGlobal("isSecureContext", true)
    const locks = Object.getOwnPropertyDescriptor(navigator, "locks")
    Object.defineProperty(navigator, "locks", {
        configurable: true, value: { request: async (_key: string, _opts: unknown, run: () => unknown) => run() },
    })
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({ email: "first@example.test", notification_preference: "NONE" })))
    localStorage.setItem("chronoverse.account", JSON.stringify({ token: "selection-source", phase: "bootstrap-eligible" }))
    let client: QueryClient
    function Protected() {
        client = useQueryClient()
        return <LogsViewer workflowId="w1" jobId="j1" jobStatus="COMPLETED" completedAt="2026-01-01T00:00:30Z" />
    }
    const stop = enableAccountCoordination()
    const page = render(<AccountBoundary><Protected /></AccountBoundary>)
    try {
        await loadedLines(20)
        await clickLine(3)
        expect(fragment()).toBe("#L3")
        expect(isSelected(3)).toBe(true)
        expect(row(3).textContent).toContain("retained 38")
        const refreshedPage = { ...newerPage, logs: newerPage.logs.map((entry) => entry.event_id === "e:38" ? { ...entry, event_id: "replacement-log", message: "refreshed 38" } : entry) }
        const refreshResponse = Promise.withResolvers<typeof refreshedPage>()
        mocks.fetchApiJson.mockReturnValueOnce(refreshResponse.promise)
        const refresh = screen.getByRole("button", { name: "Refresh logs" })
        fireEvent.click(refresh)
        const retainedDataUpdated = Promise.withResolvers<void>()
        const logsKey = queryKeys.job.logs("w1", "j1", "COMPLETED")
        const unsubscribe = client!.getQueryCache().subscribe((event) => {
            if (event.type !== "updated" || event.action.type !== "success" || JSON.stringify(event.query.queryKey) !== JSON.stringify(logsKey)) return
            // The old response made it into its own cache while its token was
            // current. Model a peer holding the lock and publishing pending before
            // the render notification runs, with the storage event still queued.
            if (peerSignsOut) localStorage.setItem("chronoverse.account", JSON.stringify({ token: "peer-logout", phase: "pending" }))
            retainedDataUpdated.resolve()
        })
        try {
            await act(async () => {
                refreshResponse.resolve(refreshedPage)
                await retainedDataUpdated.promise
            })
            await waitFor(() => expect((peerSignsOut && !accountView().account) || screen.queryByText("refreshed 38")).toBeTruthy())
            if (peerSignsOut) {
                localStorage.setItem("chronoverse.account", JSON.stringify({ token: "peer-logout", phase: "signed-out" }))
                await act(async () => window.dispatchEvent(new StorageEvent("storage", { key: "chronoverse.account" })))
                await screen.findByText("You are signed out of this dashboard.")
            }
            expect(fragment()).toBe(peerSignsOut ? "#L3" : "")
        } finally { unsubscribe() }
    } finally {
        await act(async () => page.unmount())
        stop()
        if (locks) Object.defineProperty(navigator, "locks", locks)
        else Reflect.deleteProperty(navigator, "locks")
        localStorage.clear()
        sessionStorage.clear()
        delete document.documentElement.dataset.accountSuspended
    }
})
