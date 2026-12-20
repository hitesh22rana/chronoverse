// @vitest-environment jsdom
/**
 * Mounted lifecycle tests for the live log stream and the raw download owned by
 * `useJobLogs`.
 *
 * Only boundaries are faked: the transport (`@/lib/api/client`), the Next.js
 * navigation hooks, `sonner`, the browser `EventSource` constructor that jsdom
 * does not implement, and the anchor download/`URL.createObjectURL` pair that
 * jsdom does not implement either. The hook, react-query and the log merge
 * helpers run for real, so every assertion is an observable rendering or
 * callback outcome instead of an implementation call-order mock.
 */
import { MutationCache, QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, render, screen, waitFor } from "@testing-library/react"
import { useEffect, useState } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { MockInstance } from "vitest"

import { useWorkflowScope } from "@/features/workflows/workflow-freshness"
import { useWorkflowDetails } from "@/features/workflows/use-workflow-details"
import { queryKeys } from "@/lib/api/query-keys"

import type { JobLog } from "./types"
import { useJobLogs } from "./use-job-logs"

const mocks = vi.hoisted(() => ({
    pathname: "/workflows/w1/jobs/j1",
    search: "",
    push: vi.fn(),
    replace: vi.fn(),
    fetchApi: vi.fn(),
    fetchApiJson: vi.fn(),
    toast: { error: vi.fn(), success: vi.fn(), warning: vi.fn() },
    sources: [] as unknown[],
    notify: null as null | (() => void),
    downloads: [] as HTMLAnchorElement[],
    downloadComplete: vi.fn(),
    lateSignal: null as AbortSignal | null,
    anchorClick: null as unknown as MockInstance<() => void>,
    objectUrls: [] as string[],
    revoked: [] as string[],
}))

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

class FakeEventSource {
    static CONNECTING = 0
    static OPEN = 1
    static CLOSED = 2

    readonly url: string
    readonly init: unknown
    readyState: number = FakeEventSource.OPEN
    closed = false
    onerror: (() => void) | null = null
    readonly registered = new Map<string, Set<(_event: unknown) => void>>()
    readonly removed: string[] = []

    constructor(url: string, init?: unknown) {
        this.url = url
        this.init = init
        mocks.sources.push(this)
    }

    addEventListener(type: string, listener: (_event: unknown) => void) {
        const listeners = this.registered.get(type) ?? new Set()
        listeners.add(listener)
        this.registered.set(type, listeners)
    }

    removeEventListener(type: string, listener: (_event: unknown) => void) {
        this.removed.push(type)
        this.registered.get(type)?.delete(listener)
    }

    close() {
        this.closed = true
        this.readyState = FakeEventSource.CLOSED
    }

    emitLog(payload: unknown) {
        const data = typeof payload === "string" ? payload : JSON.stringify(payload)
        this.dispatch("log", new MessageEvent("log", { data }))
    }

    emitStreamError() {
        this.dispatch("error", new Event("error"))
    }

    private dispatch(type: string, event: unknown) {
        for (const listener of [...(this.registered.get(type) ?? [])]) {
            listener(event)
        }
    }
}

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

const retainedLog = (sequenceNum: number) => ({
    event_id: `e:${sequenceNum}`,
    sequence_num: sequenceNum,
    message: `retained line ${sequenceNum}`,
    timestamp: new Date(Date.UTC(2026, 0, 1, 0, 0, sequenceNum)).toISOString(),
    stream: "stdout",
})

const liveWire = (sequenceNum: number, overrides: Record<string, unknown> = {}) => ({
    event_id: `e:${sequenceNum}`,
    sequence_num: sequenceNum,
    message: `live line ${sequenceNum}`,
    timestamp: new Date(Date.UTC(2026, 0, 1, 0, 1, sequenceNum)).toISOString(),
    stream: "stdout",
    ...overrides,
})

const sequences = () =>
    [...screen.getAllByRole("listitem")].map((row) => row.getAttribute("data-sequence"))

function JobLogsHarness({ jobStatus }: { jobStatus: string }) {
    const { logs, isLoading, error, updateSearchQuery, applyStreamFilter, downloadLogsMutation, isDownloadLogsMutationLoading, fetchNextPage, refreshLogs } =
        useJobLogs("w1", "j1", jobStatus)
    return (
        <div>
            <p data-testid="loading">{String(isLoading)}</p>
            <p data-testid="error">{error ? error.message : "none"}</p>
            <p data-testid="downloading">{String(isDownloadLogsMutationLoading)}</p>
            <button type="button" onClick={() => { void fetchNextPage() }}>load more</button>
            <button type="button" onClick={() => { void refreshLogs() }}>refresh logs</button>
            <button type="button" onClick={() => updateSearchQuery("timeout")}>search timeout</button>
            <button type="button" onClick={() => updateSearchQuery("")}>clear search</button>
            <button type="button" onClick={() => applyStreamFilter("stderr")}>filter stderr</button>
            <button type="button" onClick={() => downloadLogsMutation.mutate({ filename: "job-logs.txt", format: "json" }, { onSuccess: mocks.downloadComplete })}>
                download json
            </button>
            <ul>
                {logs.map((log: JobLog) => (
                    <li key={`${log.event_id}-${log.sequence_num}`} data-sequence={log.sequence_num}>
                        {log.message}
                    </li>
                ))}
            </ul>
        </div>
    )
}

function renderJobLogs(jobStatus: string, mutationCache?: MutationCache) {
    const queryClient = new QueryClient({
        mutationCache,
        defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    })

    // The harness subscribes so the fake router can re-render the view after a
    // push, the way the Next.js router would after a real navigation.
    function Harness({ status }: { status: string }) {
        const [, setTick] = useState(0)
        const { deleteWorkflow } = useWorkflowDetails("w1")
        const scope = useWorkflowScope("w1")
        useEffect(() => {
            mocks.notify = () => setTick((tick) => tick + 1)
            return () => {
                mocks.notify = null
            }
        }, [])
        return <>
            <JobLogsHarness jobStatus={status} />
            <button onClick={() => deleteWorkflow()}>delete workflow</button>
            <button onClick={() => { mocks.lateSignal = scope.signal() }}>start stream signal</button>
        </>
    }

    const view = render(
        <QueryClientProvider client={queryClient}>
            <Harness status={jobStatus} />
        </QueryClientProvider>,
    )
    return {
        ...view,
        queryClient,
        setJobStatus: (next: string) => view.rerender(
            <QueryClientProvider client={queryClient}>
                <Harness status={next} />
            </QueryClientProvider>,
        ),
    }
}

beforeEach(() => {
    mocks.pathname = "/workflows/w1/jobs/j1"
    mocks.search = ""
    mocks.sources.length = 0
    mocks.notify = null
    mocks.push.mockClear().mockImplementation((url: string) => {
        const parsed = new URL(url, "http://localhost")
        mocks.pathname = parsed.pathname
        mocks.search = parsed.searchParams.toString()
        mocks.notify?.()
    })
    mocks.replace.mockClear()
    mocks.fetchApi.mockReset()
    mocks.fetchApiJson.mockReset().mockImplementation(async (url: string) => {
        if (url.includes("/logs/search")) {
            return { id: "j1", workflow_id: "w1", logs: [retainedLog(2), retainedLog(1)], highlight_token: "timeout" }
        }
        if (url.includes("/logs")) {
            return { id: "j1", workflow_id: "w1", logs: [retainedLog(3), retainedLog(2), retainedLog(1)] }
        }
        if (url.includes("/workflows/w1")) {
            return workflow
        }
        throw new Error(`unexpected transport call: ${url}`)
    })
    mocks.toast.error.mockClear()
    mocks.toast.success.mockClear()
    mocks.toast.warning.mockClear()
    mocks.downloads.length = 0
    mocks.downloadComplete.mockClear()
    mocks.lateSignal = null
    mocks.objectUrls.length = 0
    mocks.revoked.length = 0
    // jsdom implements neither object URLs nor anchor downloads; stand in for
    // the browser download surface only.
    const UrlWithObjectUrls = class extends URL {}
    const urlStub = UrlWithObjectUrls as unknown as { createObjectURL: () => string, revokeObjectURL: (_url: string) => void }
    urlStub.createObjectURL = () => {
        const url = `blob:http://localhost/${mocks.objectUrls.length + 1}`
        mocks.objectUrls.push(url)
        return url
    }
    urlStub.revokeObjectURL = (url: string) => {
        mocks.revoked.push(url)
    }
    vi.stubGlobal("URL", UrlWithObjectUrls)
    // jsdom cannot perform a download; the anchor the hook builds is still
    // observable through the click it triggers.
    mocks.anchorClick = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {
        mocks.downloads.push(vi.mocked(HTMLAnchorElement.prototype.click).mock.instances.at(-1) as HTMLAnchorElement)
    })
    vi.stubGlobal("EventSource", FakeEventSource)
})

afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
})

it.each([
    ["retained", "", undefined],
    ["retained", "", null],
    ["search", "q=timeout", undefined],
    ["search", "q=timeout", null],
] as const)("normalizes an empty %s response (query=%s, logs=%s)", async (_kind, search, logs) => {
    mocks.search = search
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("/logs")) {
            return { id: "j1", workflow_id: "w1", ...(logs === null ? { logs } : {}) }
        }
        return workflow
    })

    renderJobLogs("COMPLETED")

    await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledWith(
        `/workflows/w1/jobs/j1/logs${search ? `/search?${search}` : ""}`,
        "failed to fetch job logs",
        { signal: expect.any(AbortSignal) },
    ))
    await waitFor(() => expect(screen.getByTestId("loading").textContent).toBe("false"))
    expect(screen.getByTestId("error").textContent).toBe("none")
    expect(screen.queryAllByRole("listitem")).toEqual([])
    expect(mocks.toast.error).not.toHaveBeenCalled()
})

it("renders live stream messages merged with retained logs", async () => {
    renderJobLogs("RUNNING")
    await waitFor(() => expect(screen.getAllByRole("listitem")).toHaveLength(3))

    const source = mocks.sources[0] as FakeEventSource
    expect(source.url).toBe("/workflows/w1/jobs/j1/events")
    expect(source.init).toEqual({ withCredentials: true })

    await act(async () => {
        source.emitLog(liveWire(4))
    })
    await waitFor(() => expect(sequences()).toEqual(["4", "3", "2", "1"]))
    expect(screen.getByText("live line 4")).toBeTruthy()

    // A replayed stream event, and a stream event that repeats an already
    // retained event id, both resolve to a single row.
    await act(async () => {
        source.emitLog(liveWire(4, { message: "live line 4 replayed" }))
        source.emitLog(liveWire(3, { message: "live line 3 replayed" }))
    })
    expect(sequences()).toEqual(["4", "3", "2", "1"])

    // Undecodable payloads are dropped rather than breaking the stream.
    await act(async () => {
        source.emitLog("not json")
    })
    expect(sequences()).toEqual(["4", "3", "2", "1"])
})

it("closes the stream and stops applying logs when the job leaves the running state", async () => {
    const view = renderJobLogs("RUNNING")
    await waitFor(() => expect(mocks.sources).toHaveLength(1))
    const source = mocks.sources[0] as FakeEventSource

    await act(async () => {
        view.setJobStatus("COMPLETED")
    })

    await waitFor(() => expect(source.closed).toBe(true))
    expect(source.removed).toEqual(expect.arrayContaining(["log", "error"]))
    expect(mocks.sources).toHaveLength(1)

    await act(async () => {
        source.emitLog(liveWire(9))
    })
    expect(screen.queryByText("live line 9")).toBeNull()
})

it("closes the stream when the view unmounts", async () => {
    const view = renderJobLogs("RUNNING")
    await waitFor(() => expect(mocks.sources).toHaveLength(1))
    const source = mocks.sources[0] as FakeEventSource

    view.unmount()

    expect(source.closed).toBe(true)
    expect(source.removed).toEqual(expect.arrayContaining(["log", "error"]))
})

it("pauses streaming while a search filter is active and resumes with a fresh stream", async () => {
    renderJobLogs("RUNNING")
    await waitFor(() => expect(mocks.sources).toHaveLength(1))
    const first = mocks.sources[0] as FakeEventSource

    await act(async () => {
        screen.getByText("search timeout").click()
    })

    await waitFor(() => expect(first.closed).toBe(true))
    expect(mocks.sources).toHaveLength(1)
    await waitFor(() => expect(sequences()).toEqual(["2", "1"]))

    await act(async () => {
        screen.getByText("clear search").click()
    })

    await waitFor(() => expect(mocks.sources).toHaveLength(2))
    const second = mocks.sources[1] as FakeEventSource
    expect(second.url).toBe("/workflows/w1/jobs/j1/events")
    await waitFor(() => expect(sequences()).toEqual(["3", "2", "1"]))
    await act(async () => {
        first.emitLog(liveWire(9))
        second.emitLog(liveWire(4))
    })
    expect(sequences()).toEqual(["4", "3", "2", "1"])
})

it("reports stream failures and stays silent for a normal close", async () => {
    renderJobLogs("RUNNING")
    await waitFor(() => expect(mocks.sources).toHaveLength(1))
    const source = mocks.sources[0] as FakeEventSource

    await act(async () => {
        source.emitStreamError()
    })
    expect(mocks.toast.error).toHaveBeenCalledWith("Log stream error")

    mocks.toast.error.mockClear()
    source.readyState = FakeEventSource.CONNECTING
    await act(async () => {
        source.onerror?.()
    })
    expect(mocks.toast.error).toHaveBeenCalledWith("Lost connection to log stream")

    mocks.toast.error.mockClear()
    source.readyState = FakeEventSource.CLOSED
    await act(async () => {
        source.onerror?.()
    })
    expect(mocks.toast.error).not.toHaveBeenCalled()
})

it("reports a retained log read failure and keeps the error visible", async () => {
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("/logs")) {
            throw new Error("failed to fetch job logs: boom")
        }
        return workflow
    })

    renderJobLogs("COMPLETED")

    await waitFor(() => expect(screen.getByTestId("error").textContent).toBe("failed to fetch job logs: boom"))
    expect(mocks.toast.error).toHaveBeenCalledWith("failed to fetch job logs: boom")
    expect(mocks.sources).toHaveLength(0)
})

it("reports a failed search read instead of the retained read", async () => {
    renderJobLogs("COMPLETED")
    await waitFor(() => expect(screen.getAllByRole("listitem")).toHaveLength(3))

    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (url.includes("/logs/search")) {
            throw new Error("failed to fetch job logs: search backend down")
        }
        if (url.includes("/logs")) {
            return { id: "j1", workflow_id: "w1", logs: [retainedLog(3), retainedLog(2), retainedLog(1)] }
        }
        return workflow
    })

    await act(async () => {
        screen.getByText("search timeout").click()
    })

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("failed to fetch job logs: search backend down"))
    expect(screen.getByTestId("error").textContent).toBe("failed to fetch job logs: search backend down")
    // A failed search must not resurrect retained rows as if they matched.
    expect(screen.queryByText("retained line 1")).toBeNull()
})

it("downloads the retained logs under a normalized file name and releases the object URL", async () => {
    mocks.fetchApi.mockImplementation(async () => (new Response('{"type":"complete"}\n', { headers: { "Content-Type": "application/x-ndjson" } })))
    renderJobLogs("COMPLETED")
    await waitFor(() => expect(screen.getAllByRole("listitem")).toHaveLength(3))

    await act(async () => {
        screen.getByText("download json").click()
    })

    await waitFor(() => expect(mocks.downloads).toHaveLength(1))
    expect(mocks.fetchApi).toHaveBeenCalledWith("/workflows/w1/jobs/j1/logs/raw", "failed to download logs", { signal: expect.any(AbortSignal) })
    // The requested .txt suffix is replaced by the requested format.
    const anchor = mocks.downloads[0]
    expect(anchor.download).toBe("job-logs.json")
    expect(anchor.href).toBe("blob:http://localhost/1")
    expect(mocks.revoked).toEqual(["blob:http://localhost/1"])
    expect(document.querySelector("a[download]")).toBeNull()
    expect(mocks.toast.success).toHaveBeenCalledWith("Logs downloaded")
    await waitFor(() => expect(screen.getByTestId("downloading").textContent).toBe("false"))
})

it("scopes the log download to the active search filter", async () => {
    mocks.fetchApi.mockImplementation(async () => (new Response('{"type":"complete"}\n', { headers: { "Content-Type": "application/x-ndjson" } })))
    renderJobLogs("COMPLETED")
    await waitFor(() => expect(screen.getAllByRole("listitem")).toHaveLength(3))

    await act(async () => {
        screen.getByText("search timeout").click()
    })
    await waitFor(() => expect(sequences()).toEqual(["2", "1"]))
    await act(async () => {
        screen.getByText("download json").click()
    })

    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalled())
    expect(mocks.fetchApi).toHaveBeenCalledWith(
        "/workflows/w1/jobs/j1/logs/raw?q=timeout",
        "failed to download logs",
        { signal: expect.any(AbortSignal) },
    )
})

it.each([
    { response: null, message: "failed to download logs: 500" },
    { response: '{"type":"error","message":"stream failed"}\n', message: "Log download failed before completion" },
    { response: '{"type":"complete"}', message: "Log download ended before completion" },
    { response: " ".repeat(8 * 1024 * 1024 + 1), message: "Log download exceeds the 8 MiB limit. Narrow the filters and retry." },
])("reports a failed download and saves no file: $message", async ({ response, message }) => {
    mocks.fetchApi.mockImplementation(async () => {
        if (response === null) throw new Error(message)
        return new Response(response, { headers: { "Content-Type": "application/x-ndjson" } })
    })
    renderJobLogs("COMPLETED")
    await waitFor(() => expect(screen.getAllByRole("listitem")).toHaveLength(3))

    await act(async () => {
        screen.getByText("download json").click()
    })

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith(message))
    expect(mocks.downloads).toHaveLength(0)
    expect(mocks.toast.success).not.toHaveBeenCalled()
    await waitFor(() => expect(screen.getByTestId("downloading").textContent).toBe("false"))
})



it("keeps pagination inert before the job has any logs", async () => {
    renderJobLogs("PENDING")
    await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledWith("/workflows/w1", "failed to fetch workflow details", { signal: expect.any(AbortSignal) }))
    expect(mocks.fetchApiJson.mock.calls.some(([url]) => String(url).includes("/logs"))).toBe(false)
    mocks.fetchApiJson.mockClear()
    await act(async () => { screen.getByText("load more").click() })
    expect(mocks.fetchApiJson).not.toHaveBeenCalled()
    expect(mocks.sources).toHaveLength(0)
    expect(screen.queryAllByRole("listitem")).toHaveLength(0)
    expect(screen.getByTestId("error").textContent).toBe("none")
})

it("closes the live stream and prevents a pending export from saving after workflow deletion", async () => {
    const exportReply = Promise.withResolvers<Response>()
    mocks.fetchApi.mockImplementation((url: string) => url.endsWith("/raw")
        ? exportReply.promise
        : Promise.resolve(new Response(null, { status: 204 })))
    const { queryClient } = renderJobLogs("RUNNING")
    await waitFor(() => expect(mocks.sources).toHaveLength(1))
    const source = mocks.sources[0] as FakeEventSource
    const searchKey = queryKeys.job.logSearch("w1", "j1", "COMPLETED", "timeout", "stderr")
    const unaffectedKey = queryKeys.job.logs("w2", "j2", "COMPLETED")
    queryClient.setQueryDefaults(searchKey, { gcTime: Infinity })
    queryClient.setQueryDefaults(unaffectedKey, { gcTime: Infinity })
    queryClient.setQueryData(searchKey, { pages: [], pageParams: [] })
    queryClient.setQueryData(unaffectedKey, { pages: [], pageParams: [] })
    const queuedError = [...(source.registered.get("error") ?? [])][0]
    const queuedLog = [...(source.registered.get("log") ?? [])][0]
    expect(queuedError).toBeDefined()
    expect(queuedLog).toBeDefined()

    await act(async () => { screen.getByText("download json").click() })
    const signal = (mocks.fetchApi.mock.calls[0]?.[2] as RequestInit).signal
    expect(signal?.aborted).toBe(false)
    await act(async () => { screen.getByText("delete workflow").click() })

    await waitFor(() => expect(source.readyState).toBe(FakeEventSource.CLOSED))
    expect(signal?.aborted).toBe(true)
    await act(async () => {
        queuedLog(new MessageEvent("log", { data: JSON.stringify(liveWire(50)) }))
        queuedError(new Event("error"))
        for (const label of ["load more", "refresh logs", "search timeout", "filter stderr", "download json", "start stream signal"]) {
            screen.getByText(label).click()
        }
    })
    expect(screen.queryByText("live line 50")).toBeNull()
    expect(mocks.lateSignal?.aborted).toBe(true)
    expect(mocks.fetchApi).toHaveBeenCalledTimes(2)
    expect(mocks.push).not.toHaveBeenCalled()
    expect(mocks.toast.error).not.toHaveBeenCalled()
    expect(queryClient.getQueryData(queryKeys.job.logs("w1", "j1", "RUNNING"))).toBeUndefined()
    expect(queryClient.getQueryData(searchKey)).toBeUndefined()
    expect(queryClient.getQueryData(unaffectedKey)).toEqual({ pages: [], pageParams: [] })
    await act(async () => {
        exportReply.resolve(new Response('{"type":"complete"}\n', {
            headers: { "Content-Type": "application/x-ndjson" },
        }))
    })
    expect(mocks.downloads).toHaveLength(0)
    expect(mocks.objectUrls).toHaveLength(0)
    expect(mocks.toast.success).not.toHaveBeenCalledWith("Logs downloaded")
})

it("resumes paging with the fresh cursor without canceling refresh", async () => {
    const fresh = Promise.withResolvers<{ logs: ReturnType<typeof retainedLog>[], cursor: string }>()
    let refreshSignal: AbortSignal | undefined
    let firstPages = 0
    const cursors: string[] = []
    mocks.fetchApiJson.mockImplementation((url: string, _message: string, init: RequestInit) => {
        if (!url.includes("/logs")) return Promise.resolve(workflow)
        const cursor = new URL(url, "http://localhost").searchParams.get("cursor")
        if (cursor) {
            cursors.push(cursor)
            return Promise.resolve({ logs: [retainedLog(1)] })
        }
        if (++firstPages === 1) return Promise.resolve({ logs: [retainedLog(2)], cursor: "old" })
        refreshSignal = init.signal ?? undefined
        return fresh.promise
    })
    renderJobLogs("COMPLETED")
    expect(await screen.findByText("retained line 2")).toBeTruthy()
    act(() => screen.getByText("refresh logs").click())
    await waitFor(() => expect(refreshSignal).toBeDefined())
    act(() => {
        screen.getByText("load more").click()
        screen.getByText("load more").click()
    })
    expect(refreshSignal?.aborted).toBe(false)
    expect(cursors).toEqual([])
    await act(async () => fresh.resolve({ logs: [retainedLog(2)], cursor: "new" }))
    expect(await screen.findByText("retained line 1")).toBeTruthy()
    expect(cursors).toEqual(["new"])
})

it("drops download feedback and dialog completion after workflow retirement", async () => {
    const feedback = Promise.withResolvers<void>()
    mocks.fetchApi.mockImplementation(async (url: string) => url.endsWith("/raw")
        ? new Response('{"type":"complete"}\n', { headers: { "Content-Type": "application/x-ndjson" } })
        : new Response(null, { status: 204 }))
    const mutationCache = new MutationCache({
        onSuccess: (_reply, submitted) => submitted && typeof submitted === "object" && "filename" in submitted
            ? feedback.promise
            : undefined,
    })
    renderJobLogs("COMPLETED", mutationCache)
    await waitFor(() => expect(screen.getAllByRole("listitem")).toHaveLength(3))
    act(() => screen.getByText("download json").click())
    await waitFor(() => expect(mocks.downloads).toHaveLength(1))
    act(() => screen.getByText("delete workflow").click())
    await waitFor(() => expect(mocks.toast.success).toHaveBeenCalledWith("Workflow deleted"))
    await act(async () => { feedback.resolve() })
    expect(mocks.toast.success).not.toHaveBeenCalledWith("Logs downloaded")
    expect(mocks.downloadComplete).not.toHaveBeenCalled()
    expect(mocks.downloads).toHaveLength(1)
})

it.each(["filter change", "no next page", "refresh failure"] as const)(
    "discards paging after %s instead of reusing the previous cursor",
    async (ending) => {
        const refresh = Promise.withResolvers<{ logs: ReturnType<typeof retainedLog>[] }>()
        let firstPages = 0
        const cursors: string[] = []
        mocks.fetchApiJson.mockImplementation((url: string) => {
            if (!url.includes("/logs")) return Promise.resolve(workflow)
            if (url.includes("/search")) return Promise.resolve({ logs: [retainedLog(7)] })
            const cursor = new URL(url, "http://localhost").searchParams.get("cursor")
            if (cursor) {
                cursors.push(cursor)
                return Promise.resolve({ logs: [] })
            }
            if (++firstPages === 1) return Promise.resolve({ logs: [retainedLog(2)], cursor: "old" })
            return refresh.promise
        })
        renderJobLogs("COMPLETED")
        expect(await screen.findByText("retained line 2")).toBeTruthy()
        act(() => screen.getByText("refresh logs").click())
        await waitFor(() => expect(firstPages).toBe(2))
        act(() => screen.getByText("load more").click())
        if (ending === "filter change") {
            act(() => screen.getByText("search timeout").click())
            expect(await screen.findByText("retained line 7")).toBeTruthy()
        }
        await act(async () => {
            if (ending === "refresh failure") refresh.reject(new Error("refresh failed"))
            else refresh.resolve({ logs: [retainedLog(3)], ...(ending === "filter change" && { cursor: "new" }) })
        })
        expect(cursors).toEqual([])
    },
)

it.each([false, true])("preserves page load before refresh (filter changed=%s)", async (changed) => {
    const older = Promise.withResolvers<{ logs: ReturnType<typeof retainedLog>[] }>()
    let pageSignal: AbortSignal | undefined
    let firstPages = 0
    mocks.fetchApiJson.mockImplementation((url: string, _message: string, init: RequestInit) => {
        if (!url.includes("/logs")) return Promise.resolve(workflow)
        if (url.includes("/search")) return Promise.resolve({ logs: [retainedLog(7)] })
        if (url.includes("cursor=")) {
            pageSignal = init.signal ?? undefined
            return older.promise
        }
        firstPages++
        return Promise.resolve({ logs: [retainedLog(2)], cursor: "older" })
    })
    renderJobLogs("COMPLETED")
    expect(await screen.findByText("retained line 2")).toBeTruthy()
    act(() => screen.getByText("load more").click())
    await waitFor(() => expect(pageSignal).toBeDefined())
    act(() => screen.getByText("refresh logs").click())
    expect(pageSignal?.aborted).toBe(false)
    expect(firstPages).toBe(1)
    if (changed) {
        act(() => screen.getByText("search timeout").click())
        expect(await screen.findByText("retained line 7")).toBeTruthy()
    }
    await act(async () => older.resolve({ logs: [retainedLog(1)] }))
    if (changed) {
        expect(firstPages).toBe(1)
        expect(screen.queryByText("retained line 1")).toBeNull()
        return
    }
    await waitFor(() => expect(firstPages).toBe(2))
    expect(await screen.findByText("retained line 1")).toBeTruthy()
})

it("fetches newer logs once after a manual refresh joins an older background read", async () => {
    const background = Promise.withResolvers<{ logs: ReturnType<typeof retainedLog>[] }>()
    let reads = 0
    let backgroundSignal: AbortSignal | null | undefined
    mocks.fetchApiJson.mockImplementation((url: string, _message: string, init: RequestInit) => {
        if (!url.includes("/logs")) return Promise.resolve(workflow)
        reads++
        if (reads === 2) {
            backgroundSignal = init.signal
            return background.promise
        }
        return Promise.resolve({ logs: [retainedLog(reads === 1 ? 1 : 2)] })
    })
    const { queryClient } = renderJobLogs("COMPLETED")
    expect(await screen.findByText("retained line 1")).toBeTruthy()
    act(() => {
        void queryClient.refetchQueries({ queryKey: queryKeys.job.logs("w1", "j1", "COMPLETED") })
    })
    await waitFor(() => expect(reads).toBe(2))
    act(() => {
        screen.getByText("refresh logs").click()
        screen.getByText("refresh logs").click()
    })
    expect(backgroundSignal?.aborted).toBe(false)
    expect(reads).toBe(2)
    await act(async () => { background.resolve({ logs: [retainedLog(1)] }) })
    expect(await screen.findByText("retained line 2")).toBeTruthy()
    expect(reads).toBe(3)
})
