// @vitest-environment jsdom
/**
 * Mounted tests for the workflow list hook: how the address becomes a list
 * request, how paging/search/filter navigation is written back, and what a
 * create does to the cache, the URL and the user-visible result.
 *
 * Only the transport, the navigation hooks and `sonner` are mocked;
 * react-query runs for real.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, renderHook, waitFor } from "@testing-library/react"
import type { ReactNode } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import type { CreateWorkflowPayload, Workflow } from "./types"
import { useAuth } from "@/features/auth/use-auth"
import { useUserAnalytics } from "@/features/analytics/use-user-analytics"
import * as coordinator from "@/features/auth/account-coordination"
import { queryKeys } from "@/lib/api/query-keys"
import { useWorkflowDetails } from "./use-workflow-details"
import { useWorkflowScope } from "./workflow-freshness"
import { useWorkflows } from "./use-workflows"

const mocks = vi.hoisted(() => ({
    pathname: "/",
    search: "",
    push: vi.fn(),
    back: vi.fn(),
    replace: vi.fn(),
    fetchApi: vi.fn(),
    fetchApiJson: vi.fn(),
    toast: { error: vi.fn(), success: vi.fn(), warning: vi.fn() },
    list: null as unknown,
    holdCreate: false,
    releaseCreate: null as null | (() => void),
}))

vi.mock("next/navigation", () => ({
    usePathname: () => mocks.pathname,
    useRouter: () => ({ push: mocks.push, back: mocks.back, replace: mocks.replace }),
    useSearchParams: () => new URLSearchParams(mocks.search),
}))

vi.mock("sonner", () => ({ toast: mocks.toast, Toaster: () => null }))

vi.mock("@/lib/api/client", () => ({
    fetchApi: mocks.fetchApi,
    fetchApiJson: mocks.fetchApiJson,
    createIdempotencyKey: () => "idempotency-key",
}))

const workflow = (overrides: Partial<Workflow> = {}): Workflow => ({
    id: "w1",
    name: "Nightly container",
    kind: "CONTAINER",
    payload: JSON.stringify({ image: "alpine:latest" }),
    build_status: "COMPLETED",
    interval: 15,
    max_consecutive_job_failures_allowed: 3,
    log_retention: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    ...overrides,
})

const payload: CreateWorkflowPayload = {
    name: "Nightly container",
    kind: "CONTAINER",
    payload: JSON.stringify({ image: "alpine:latest" }),
    interval: 15,
    max_consecutive_job_failures_allowed: 3,
    log_retention: true,
}

/** The mocked transport records `[url, errorMessage, init]` per call. */
const recordedWrite = () => mocks.fetchApi.mock.calls.at(-1) as [string, string, RequestInit]
const listRequests = () => mocks.fetchApiJson.mock.calls.map((call) => String(call[0]))
const lastListRequest = () => listRequests().at(-1)
const lastPush = () => mocks.push.mock.calls.at(-1)?.[0] as string

function renderUseWorkflows(search = "", options: { poll?: boolean } = {}) {
    mocks.search = search
    const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    return {
        ...renderHook(() => useWorkflows(options), { wrapper }),
        queryClient,
    }
}

beforeEach(() => {
    mocks.pathname = "/"
    mocks.search = ""
    mocks.list = { workflows: [workflow()] }
    mocks.push.mockClear()
    mocks.back.mockClear()
    mocks.replace.mockClear()
    mocks.toast.error.mockClear()
    mocks.toast.success.mockClear()
    mocks.holdCreate = false
    mocks.releaseCreate = null
    mocks.fetchApi.mockReset().mockImplementation(async () => {
        if (mocks.holdCreate) {
            await new Promise<void>((resolve) => {
                mocks.releaseCreate = resolve
            })
        }
        return { ok: true, status: 201 }
    })
    mocks.fetchApiJson.mockReset().mockImplementation(async () => mocks.list)
})

afterEach(cleanup)

it("asks for the unfiltered list and reports what came back", async () => {
    mocks.list = { workflows: [workflow(), workflow({ id: "w2", name: "API heartbeat" })], cursor: "cursor-2" }
    const { result } = renderUseWorkflows()

    await waitFor(() => expect(result.current.workflows).toHaveLength(2))
    expect(lastListRequest()).toBe("/workflows")
    expect(result.current.pagination.hasNextPage).toBe(true)
    expect(result.current.pagination.hasPreviousPage).toBe(false)
    expect(result.current.pagination.currentPage).toBe("first")
    expect(result.current.searchQuery).toBe("")
    // A fresh QueryClient reports no request in flight once the list resolved.
    expect(result.current.isLoading).toBe(false)
    expect(mocks.toast.error).not.toHaveBeenCalled()
})

it.each([
    ["terminated", "status=TERMINATED", "/workflows?terminated=true"],
    ["a build status", "status=COMPLETED", "/workflows?build_status=COMPLETED"],
    ["a kind", "kind=HEARTBEAT", "/workflows?kind=HEARTBEAT"],
    ["an interval range", "interval_min=5&interval_max=60", "/workflows?interval_min=5&interval_max=60"],
    ["everything", "cursor=c1&query=night&status=TERMINATED&kind=CONTAINER&interval_min=5", "/workflows?cursor=c1&query=night&terminated=true&kind=CONTAINER&interval_min=5"],
])("translates %s from the address into the list request", async (_label, search, expected) => {
    renderUseWorkflows(search)

    await waitFor(() => expect(lastListRequest()).toBe(expected))
})

it.each([
    ["interval_min=0"],
    ["interval_min=-5"],
    ["interval_min=10081"],
    ["interval_min=five"],
])("drops an unusable interval bound (%s) instead of passing it on", async (search) => {
    renderUseWorkflows(search)

    await waitFor(() => expect(lastListRequest()).toBe("/workflows"))
})

it("ignores list filters while the address belongs to another page", async () => {
    mocks.pathname = "/workflows/w1"
    renderUseWorkflows("status=TERMINATED&kind=HEARTBEAT&cursor=c1")

    await waitFor(() => expect(lastListRequest()).toBe("/workflows"))
})

it("reports a failed list load and keeps the collection empty", async () => {
    mocks.fetchApiJson.mockRejectedValue(new Error("failed to fetch workflows: offline"))
    const { result } = renderUseWorkflows()

    await waitFor(() =>
        expect(mocks.toast.error).toHaveBeenCalledWith("failed to fetch workflows: offline"),
    )
    expect(result.current.workflows).toEqual([])
})

it("walks the list forward and back through the cursor", async () => {
    mocks.list = { workflows: [workflow()], cursor: "cursor-2" }
    const { result } = renderUseWorkflows("query=night&cursor=c1")
    await waitFor(() => expect(result.current.pagination.hasNextPage).toBe(true))
    expect(result.current.pagination.hasPreviousPage).toBe(true)
    expect(result.current.pagination.currentPage).toBe("paginated")

    act(() => {
        result.current.pagination.goToNextPage()
    })
    expect(lastPush()).toBe("?query=night&cursor=cursor-2")

    act(() => {
        result.current.pagination.goToPreviousPage()
    })
    expect(mocks.back).toHaveBeenCalledTimes(1)

    act(() => {
        result.current.pagination.resetPagination()
    })
    expect(lastPush()).toBe("?query=night")
})

it("refuses to page forward without a cursor", async () => {
    const { result } = renderUseWorkflows()
    await waitFor(() => expect(result.current.workflows).toHaveLength(1))

    let moved: boolean | undefined
    act(() => {
        moved = result.current.pagination.goToNextPage()
    })

    expect(moved).toBe(false)
    expect(mocks.push).not.toHaveBeenCalled()
})

it("resets paging when the search text changes and removes it when cleared", async () => {
    const { result, rerender } = renderUseWorkflows("cursor=c1")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?cursor=c1"))

    act(() => {
        result.current.updateSearchQuery("nightly")
    })
    expect(lastPush()).toBe("?query=nightly")
    mocks.search = lastPush().slice(1)
    rerender()

    act(() => {
        result.current.updateSearchQuery("")
    })
    expect(lastPush()).toBe("?")
})

it("writes applied filters over the address and resets the cursor", async () => {
    const { result, rerender } = renderUseWorkflows("cursor=c1&query=night&status=FAILED")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?cursor=c1&query=night&build_status=FAILED"))

    act(() => {
        result.current.applyAllFilters({ status: "COMPLETED", kind: "HEARTBEAT", intervalMin: "5", intervalMax: "60" })
    })
    expect(lastPush()).toBe("?query=night&status=COMPLETED&kind=HEARTBEAT&interval_min=5&interval_max=60")
    mocks.search = lastPush().slice(1)
    rerender()

    // "ALL" is the unset choice for each select, and bad intervals are dropped.
    act(() => {
        result.current.applyAllFilters({ status: "ALL", kind: "ALL", intervalMin: "0", intervalMax: "" })
    })
    expect(lastPush()).toBe("?query=night")
})

it("clears every filter but keeps the search text", async () => {
    const { result } = renderUseWorkflows("query=night&status=FAILED&kind=HEARTBEAT&interval_min=5")
    await waitFor(() => expect(result.current.statusFilter).toBe("FAILED"))
    expect(result.current.intervalMin).toBe("5")

    act(() => {
        result.current.clearAllFilters()
    })

    expect(lastPush()).toBe("?query=night")
})

it("clears every filter down to a bare address when nothing is searched", async () => {
    const { result } = renderUseWorkflows("status=FAILED&kind=HEARTBEAT&interval_min=5")
    await waitFor(() => expect(result.current.statusFilter).toBe("FAILED"))

    act(() => {
        result.current.clearAllFilters()
    })

    expect(lastPush()).toBe("?")
})

it("re-requests the list on demand", async () => {
    const { result } = renderUseWorkflows("status=FAILED")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?build_status=FAILED"))
    const before = listRequests().length

    await act(async () => {
        await result.current.refetch()
    })

    expect(listRequests()).toHaveLength(before + 1)
    expect(lastListRequest()).toBe("/workflows?build_status=FAILED")
})

it("polls an idle list slowly and a building list quickly", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
        mocks.list = { workflows: [workflow({ build_status: "COMPLETED" })] }
        const idle = renderUseWorkflows("", { poll: true })
        await waitFor(() => expect(idle.result.current.workflows).toHaveLength(1))
        const idleRequests = listRequests().length

        await act(async () => {
            await vi.advanceTimersByTimeAsync(59_000)
        })
        expect(listRequests()).toHaveLength(idleRequests)

        await act(async () => {
            await vi.advanceTimersByTimeAsync(1_000)
        })
        expect(listRequests()).toHaveLength(idleRequests + 1)
        idle.unmount()

        mocks.list = { workflows: [workflow({ build_status: "STARTED" })] }
        const active = renderUseWorkflows("", { poll: true })
        await waitFor(() => expect(active.result.current.workflows).toHaveLength(1))
        const activeRequests = listRequests().length

        await act(async () => {
            await vi.advanceTimersByTimeAsync(5_000)
        })
        expect(listRequests()).toHaveLength(activeRequests + 1)
        active.unmount()
    } finally {
        vi.useRealTimers()
    }
})

it("polls at the idle rate when the only building workflow is terminated", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
        mocks.list = { workflows: [workflow({ build_status: "STARTED", terminated_at: "2026-01-03T00:00:00Z" })] }
        const terminated = renderUseWorkflows("", { poll: true })
        await waitFor(() => expect(terminated.result.current.workflows).toHaveLength(1))
        const requests = listRequests().length

        await act(async () => {
            await vi.advanceTimersByTimeAsync(5_000)
        })
        expect(listRequests()).toHaveLength(requests)

        await act(async () => {
            await vi.advanceTimersByTimeAsync(55_000)
        })
        expect(listRequests()).toHaveLength(requests + 1)
        terminated.unmount()
    } finally {
        vi.useRealTimers()
    }
})

it("creates a workflow, refreshes the list and reports it", async () => {
    mocks.holdCreate = true
    const { result } = renderUseWorkflows("cursor=c1")
    await waitFor(() => expect(result.current.workflows).toHaveLength(1))
    const requestsBeforeCreate = listRequests().length

    const refresh = Promise.withResolvers<{ workflows: Workflow[] }>()
    mocks.fetchApiJson.mockReturnValueOnce(refresh.promise)
    const onCreated = vi.fn()
    act(() => {
        result.current.createWorkflow(payload, onCreated)
    })

    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(1))
    const [url, , init] = recordedWrite()
    expect(url).toBe("/workflows")
    expect(init.method).toBe("POST")
    expect((init.headers as Record<string, string>)["Idempotency-Key"]).toBe("idempotency-key")
    expect(JSON.parse(String(init.body))).toEqual(payload)

    expect(result.current.isCreating).toBe(true)

    await act(async () => {
        mocks.releaseCreate?.()
    })

    await waitFor(() => expect(result.current.isCreating).toBe(false))
    expect(mocks.toast.success).toHaveBeenCalledWith("Workflow created")
    expect(onCreated).toHaveBeenCalledTimes(1)
    // A new workflow belongs on the first page, so the cursor is dropped.
    expect(lastPush()).toBe("?")
    await waitFor(() => expect(listRequests().length).toBe(requestsBeforeCreate + 1))
    await act(async () => { refresh.resolve({ workflows: [workflow()] }) })
})

it("keeps the caller informed when a create is rejected", async () => {
    mocks.fetchApi.mockRejectedValue(new Error("failed to create workflow: 422 invalid"))
    const { result } = renderUseWorkflows()
    await waitFor(() => expect(result.current.workflows).toHaveLength(1))

    const onCreated = vi.fn()
    act(() => {
        result.current.createWorkflow(payload, onCreated)
    })

    await waitFor(() =>
        expect(mocks.toast.error).toHaveBeenCalledWith("failed to create workflow: 422 invalid"),
    )
    expect(onCreated).not.toHaveBeenCalled()
    expect(mocks.push).not.toHaveBeenCalled()
    expect(result.current.isCreating).toBe(false)
})

it("hides a deleted workflow when opening a cached filter while its fresh read is pending", async () => {
    const survivor = workflow({ id: "w2", name: "Other workflow" })
    const fresh = Promise.withResolvers<{ workflows: Workflow[] }>()
    const filtered = queryKeys.workflows.list("", "nightly", "", "", "", "")
    const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    })
    queryClient.setQueryData(filtered, { workflows: [workflow(), survivor] })
    mocks.fetchApiJson.mockImplementation((url: string) => {
        if (url === "/workflows/w1") return Promise.resolve(workflow())
        if (url.includes("query=nightly")) return fresh.promise
        return Promise.resolve({ workflows: [workflow(), survivor] })
    })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    const { result, rerender } = renderHook(() => ({
        list: useWorkflows(),
        details: useWorkflowDetails("W1"),
    }), { wrapper })
    await waitFor(() => expect(result.current.list.workflows).toHaveLength(2))
    act(() => result.current.details.deleteWorkflow())
    await waitFor(() => expect(result.current.details.isWorkflowAvailable).toBe(false))

    mocks.search = "query=nightly"
    rerender()
    await waitFor(() => expect(lastListRequest()).toContain("query=nightly"))
    expect(result.current.list.workflows).toEqual([survivor])
    await act(async () => { fresh.resolve({ workflows: [survivor] }) })
})

it("refreshes owner analytics while masking the deleted name and keeping historical counts", async () => {
    const analytics = Promise.withResolvers<unknown>()
    const ownerData = {
        total_workflows: 2,
        total_jobs: 12,
        top_workflows: [
            { workflow_id: "w1", workflow_name: "Nightly", total_jobs: 8 },
            { workflow_id: "w2", workflow_name: "Other", total_jobs: 4 },
        ],
    }
    let ownerReads = 0
    mocks.fetchApiJson.mockImplementation((url: string) => {
        if (url === "/analytics") return ++ownerReads === 1 ? Promise.resolve(ownerData) : analytics.promise
        return Promise.resolve(workflow())
    })
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    const { result } = renderHook(() => ({
        owner: useUserAnalytics(true),
        workflow: useWorkflowDetails("w1"),
    }), { wrapper })
    await waitFor(() => expect(result.current.owner.data?.top_workflows[0].workflow_name).toBe("Nightly"))
    act(() => result.current.workflow.deleteWorkflow())
    await waitFor(() => expect(ownerReads).toBe(2))
    const data = result.current.owner.data
    expect(data?.total_jobs).toBe(12)
    expect(data?.top_workflows.map(({ workflow_name, total_jobs }) => [workflow_name, total_jobs]))
        .toEqual([["Deleted workflow", 8], ["Other", 4]])
    await act(async () => { analytics.resolve(ownerData) })
})

it("does not reset the address after creating from a different route", async () => {
    mocks.pathname = "/workflows/w1"
    const { result } = renderUseWorkflows()
    await waitFor(() => expect(result.current.workflows).toHaveLength(1))
    act(() => result.current.createWorkflow(payload))
    await waitFor(() => expect(mocks.toast.success).toHaveBeenCalled())
    expect(mocks.push).not.toHaveBeenCalled()
})

it.each([
    ["authenticated read", 401],
    ["sign-in", 401],
    ["authenticated read", 404],
] as const)("restores a still-existing workflow after %s following a %s", async (recovery, status) => {
    const denied = Object.assign(new Error("workflow unavailable"), { status })
    mocks.fetchApi
        .mockRejectedValueOnce(denied)
        .mockRejectedValueOnce(denied)
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
    let deniedRead = false
    mocks.fetchApiJson.mockImplementation(async (url: string) => {
        if (deniedRead) throw denied
        return url.endsWith("/w1") ? workflow() : { workflows: [workflow()] }
    })
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    const { result } = renderHook(() => ({
        auth: useAuth(),
        activeWorkflow: useWorkflowScope("w2"),
        list: useWorkflows(),
        details: useWorkflowDetails("w1"),
    }), { wrapper })

    await waitFor(() => expect(result.current.list.workflows).toHaveLength(1))
    const previousRead = result.current.details.refetch
    deniedRead = true
    act(() => result.current.details.deleteWorkflow())
    await waitFor(() => expect(result.current.list.workflows).toEqual([]))
    expect(result.current.details.isWorkflowAvailable).toBe(false)
    deniedRead = false
    if (recovery === "authenticated read") {
        await act(async () => { await result.current.list.refetch() })
        expect(result.current.list.workflows.map(({ id }) => id)).toEqual(["w1"])
        return
    }
    const previousResource = result.current.activeWorkflow.signal()
    expect(previousResource.aborted).toBe(false)
    act(() => result.current.auth.login({ email: "owner@example.test", password: "password" }))
    await waitFor(() => expect(mocks.push).toHaveBeenCalledWith("/"))

    expect(result.current.details.isWorkflowAvailable).toBe(true)
    expect(previousResource.aborted).toBe(true)
    expect(result.current.activeWorkflow.signal().aborted).toBe(false)
    await act(async () => {
        await result.current.list.refetch()
        await result.current.details.refetch()
    })
    expect(result.current.list.workflows).toHaveLength(1)
    expect(result.current.details.workflow?.id).toBe("w1")
    const reads = listRequests().length
    await act(async () => { await previousRead() })
    expect(listRequests()).toHaveLength(reads)
})

it("ignores a DELETE acknowledgment submitted by the previous session", async () => {
    const previous = Promise.withResolvers<Response>()
    const ok = new Response(null, { status: 204 })
    mocks.fetchApi.mockReturnValueOnce(previous.promise).mockResolvedValueOnce(ok)
    mocks.fetchApiJson.mockImplementation(async (url: string) => url.endsWith("/w1")
        ? workflow() : { workflows: [workflow()] })
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    const { result } = renderHook(() => ({
        auth: useAuth(),
        list: useWorkflows(),
        details: useWorkflowDetails("w1"),
    }), { wrapper })

    await waitFor(() => expect(result.current.details.workflow).toBeTruthy())
    const key = queryKeys.workflow.detail("w1")
    const savedRead = queryClient.getQueryCache().find({ queryKey: key })?.options.queryFn
    if (typeof savedRead !== "function") throw new Error("missing workflow read")
    act(() => result.current.details.deleteWorkflow())
    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(1))
    act(() => result.current.auth.login({ email: "owner@example.test", password: "password" }))
    await waitFor(() => expect(mocks.push).toHaveBeenCalledWith("/"))
    await act(async () => { previous.resolve(ok) })
    await expect(savedRead({
        client: queryClient, queryKey: key, signal: new AbortController().signal, meta: undefined,
    })).rejects.toThrow("Workflow is unavailable")
    expect(result.current.details.isWorkflowAvailable).toBe(true)
    expect(mocks.toast.success).not.toHaveBeenCalledWith("Workflow deleted")
})

it.each([true, false])("drops old list and create completions after sign-in (create succeeded=%s)", async (succeeded) => {
    const oldList = Promise.withResolvers<{ workflows: Workflow[] }>()
    const oldCreate = Promise.withResolvers<Response>()
    const ok = new Response(null, { status: 204 })
    mocks.fetchApi.mockReturnValueOnce(oldCreate.promise).mockResolvedValueOnce(ok)
    mocks.fetchApiJson.mockReturnValueOnce(oldList.promise).mockResolvedValue({})
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    const { result } = renderHook(() => ({ auth: useAuth(), list: useWorkflows() }), { wrapper })
    await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(1))
    const callback = vi.fn()
    act(() => result.current.list.createWorkflow(payload, callback))
    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(1))
    act(() => result.current.auth.login({ email: "owner@example.test", password: "password" }))
    await waitFor(() => expect(mocks.push).toHaveBeenCalledWith("/"))

    await act(async () => {
        oldList.resolve({ workflows: [workflow()] })
        if (succeeded) oldCreate.resolve(ok)
        else oldCreate.reject(new Error("late create failure"))
    })
    await waitFor(() => expect(result.current.list.isCreating).toBe(false))
    await act(async () => { await result.current.list.refetch() })
    expect(result.current.list.workflows).toEqual([])
    expect(callback).not.toHaveBeenCalled()
    expect(mocks.toast.success).not.toHaveBeenCalled()
    expect(mocks.toast.error).not.toHaveBeenCalled()
    expect(mocks.push.mock.calls).toEqual([["/"]])
})

it("does not evict a new session's workflow when old deletion cleanup finishes", async () => {
    mocks.fetchApi.mockResolvedValue(new Response(null, { status: 204 }))
    mocks.fetchApiJson.mockResolvedValue(workflow())
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    const { result } = renderHook(() => ({
        auth: useAuth(),
        details: useWorkflowDetails("w1"),
    }), { wrapper })
    await waitFor(() => expect(result.current.details.workflow).toBeTruthy())
    const cleanup = Promise.withResolvers<void>()
    const cancel = queryClient.cancelQueries.bind(queryClient)
    vi.spyOn(queryClient, "cancelQueries").mockImplementationOnce(async (...args) => {
        await cancel(...args)
        await cleanup.promise
    })
    act(() => result.current.details.deleteWorkflow())
    await waitFor(() => expect(result.current.details.isWorkflowAvailable).toBe(false))
    act(() => result.current.auth.login({ email: "owner@example.test", password: "password" }))
    await waitFor(() => expect(mocks.push).toHaveBeenCalledWith("/"))
    await act(async () => { await result.current.details.refetch() })
    await act(async () => { cleanup.resolve() })
    expect(queryClient.getQueryData(queryKeys.workflow.detail("w1"))).toEqual(workflow())
})

it("loads the cursor Next publishes before the browser URL updates", async () => {
    const enabled = vi.spyOn(coordinator, "accountCoordinationEnabled").mockReturnValue(true)
    history.replaceState(null, "", "/?query=keep")
    try {
        renderUseWorkflows("cursor=page-two&query=keep")
        await waitFor(() => expect(lastListRequest()).toBe("/workflows?cursor=page-two&query=keep"))
    } finally {
        history.replaceState(null, "", "/")
        enabled.mockRestore()
    }
})

it("drops a queued search from the account that supplied the draft", async () => {
    const original = {
        token: "first",
        user: { email: "first@example.test", notification_preference: "NONE" as const, created_at: "", updated_at: "" },
        signal: new AbortController().signal,
        workflowCursorReset: false,
    }
    const replacement = { ...original, token: "replacement" }
    let current = original
    const view = vi.spyOn(coordinator, "accountView").mockReturnValue({
        state: "continue",
        account: original,
    })
    const isCurrent = vi.spyOn(coordinator, "accountIsCurrent").mockImplementation((account) => account?.token === current.token)
    try {
        const { result } = renderUseWorkflows()
        await waitFor(() => expect(result.current.workflows).toHaveLength(1))
        const publishDraft = result.current.updateSearchQuery
        current = replacement
        view.mockReturnValue({ state: "continue", account: replacement })
        act(() => publishDraft("retired-draft"))
        expect(mocks.push).not.toHaveBeenCalled()
    } finally {
        view.mockRestore()
        isCurrent.mockRestore()
    }
})
