// @vitest-environment jsdom
// Rejected mutations preserve the cache and location through the real query lifecycle.
import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, renderHook, waitFor } from "@testing-library/react"
import type { ReactNode } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import { queryKeys } from "@/lib/api/query-keys"
import type { Workflow } from "./types"
import { useWorkflowDetails } from "./use-workflow-details"
import { resetWorkflowSession } from "./workflow-freshness"

const mocks = vi.hoisted(() => ({
    push: vi.fn(),
    back: vi.fn(),
    replace: vi.fn(),
    fetchApi: vi.fn(),
    fetchApiJson: vi.fn(),
    toast: { error: vi.fn(), success: vi.fn(), warning: vi.fn() },
    workflow: null as unknown,
}))

vi.mock("next/navigation", () => ({
    usePathname: () => "/workflows/w1",
    useRouter: () => ({ push: mocks.push, back: mocks.back, replace: mocks.replace }),
    useSearchParams: () => new URLSearchParams(),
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
    schedule: { cron_expression: "*/15 * * * *", timezone: "UTC" },
    max_consecutive_job_failures_allowed: 3,
    log_retention: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    config_revision: 1,
    ...overrides,
})

function renderUseWorkflowDetails() {
    const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    return { ...renderHook(() => useWorkflowDetails("w1"), { wrapper }), queryClient }
}

beforeEach(() => {
    mocks.workflow = workflow()
    mocks.push.mockClear()
    mocks.back.mockClear()
    mocks.replace.mockClear()
    mocks.toast.error.mockClear()
    mocks.toast.success.mockClear()
    mocks.fetchApi.mockReset()
    mocks.fetchApiJson.mockReset().mockImplementation(async () => mocks.workflow)
})

afterEach(cleanup)

type WorkflowDetails = ReturnType<typeof useWorkflowDetails>

it("polls a terminated workflow still reporting STARTED at the idle rate only", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
        mocks.workflow = workflow({ build_status: "STARTED", terminated_at: "2026-01-03T00:00:00Z" })
        const { result } = renderUseWorkflowDetails()
        await waitFor(() => expect(result.current.workflow).toBeTruthy())
        const fetches = mocks.fetchApiJson.mock.calls.length

        await act(async () => {
            await vi.advanceTimersByTimeAsync(15_000)
        })
        expect(mocks.fetchApiJson.mock.calls.length).toBe(fetches)

        await act(async () => {
            await vi.advanceTimersByTimeAsync(55_000)
        })
        expect(mocks.fetchApiJson.mock.calls.length).toBe(fetches + 1)
    } finally {
        vi.useRealTimers()
    }
})

// A rejected action must not refresh, clear or navigate away from the page.
it.each([
    {
        action: "terminate",
        method: "PATCH",
        requestMessage: "failed to terminate workflow",
        errorMessage: "failed to terminate workflow: 409 conflict",
        run: (details: WorkflowDetails) => details.terminateWorkflow(),
        error: (details: WorkflowDetails) => details.terminateError,
        isPending: (details: WorkflowDetails) => details.isTerminating,
    },
    {
        action: "delete",
        method: "DELETE",
        requestMessage: "failed to delete workflow",
        errorMessage: "failed to delete workflow: 503 unavailable",
        run: (details: WorkflowDetails) => details.deleteWorkflow(),
        error: (details: WorkflowDetails) => details.deleteError,
        isPending: (details: WorkflowDetails) => details.isDeleting,
    },
])("reports a rejected $action and leaves cache and address untouched", async ({ method, requestMessage, errorMessage, run, error, isPending }) => {
    mocks.fetchApi.mockRejectedValue(new Error(errorMessage))
    const { result, queryClient } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow?.name).toBe("Nightly container"))

    const invalidateSpy = vi.spyOn(queryClient, "invalidateQueries")
    const removeSpy = vi.spyOn(queryClient, "removeQueries")

    act(() => {
        run(result.current)
    })

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith(errorMessage))
    expect(mocks.toast.error).toHaveBeenCalledTimes(1)
    expect(mocks.fetchApi).toHaveBeenCalledTimes(1)
    const [url, message, init] = mocks.fetchApi.mock.calls[0] as [string, string, RequestInit]
    expect(url).toBe("/workflows/w1")
    expect(message).toBe(requestMessage)
    expect(init.method).toBe(method)
    expect(error(result.current)?.message).toBe(errorMessage)
    expect(isPending(result.current)).toBe(false)

    expect(invalidateSpy).not.toHaveBeenCalled()
    expect(removeSpy).not.toHaveBeenCalled()
    expect(queryClient.getQueryData(queryKeys.workflow.detail("w1"))).toEqual(mocks.workflow)
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(1)
    expect(mocks.toast.success).not.toHaveBeenCalled()
    expect(mocks.push).not.toHaveBeenCalled()
    expect(mocks.back).not.toHaveBeenCalled()
    expect(mocks.replace).not.toHaveBeenCalled()
})

it("toasts a shared workflow fetch failure once across consumers", async () => {
    mocks.fetchApiJson.mockRejectedValue(new Error("boom"))
    const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    renderHook(() => useWorkflowDetails("w1"), { wrapper })
    renderHook(() => useWorkflowDetails("w1"), { wrapper })

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("boom"))
    await act(async () => {})
    expect(mocks.toast.error).toHaveBeenCalledTimes(1)
})

it.each([false, true])("an acknowledged edit supersedes an outstanding read (cached=%s)", async (cached) => {
    const old = Promise.withResolvers<Workflow>()
    const fresh = Promise.withResolvers<Workflow>()
    let staleSignal: AbortSignal | undefined

    mocks.fetchApi.mockResolvedValue(new Response(JSON.stringify({ config_revision: 2 }), { status: 200 }))
    if (cached) mocks.fetchApiJson.mockResolvedValueOnce(workflow())
    mocks.fetchApiJson.mockImplementationOnce((_url, _msg, { signal }: RequestInit) => {
        staleSignal = signal ?? undefined
        return old.promise
    }).mockReturnValueOnce(fresh.promise)
    const { result } = renderUseWorkflowDetails()
    if (cached) {
        await waitFor(() => expect(result.current.workflow?.name).toBe("Nightly container"))
        act(() => { void result.current.refetch() })
    }
    await waitFor(() => expect(staleSignal).toBeDefined())

    const onSaved = vi.fn()
    act(() => {
        result.current.updateWorkflow({ name: "Renamed", expected_config_revision: 1 } as Parameters<WorkflowDetails["updateWorkflow"]>[0], { onSuccess: onSaved })
    })
    await waitFor(() => expect(staleSignal?.aborted).toBe(true))
    await waitFor(() => expect(onSaved).toHaveBeenCalledOnce())
    expect(result.current.isUpdating).toBe(false)
    await act(async () => {
        fresh.resolve(workflow({ name: "Renamed" }))
        old.resolve(workflow({ name: "Superseded response" }))
    })
    await waitFor(() => expect(result.current.workflow?.name).toBe("Renamed"))
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(cached ? 3 : 2)
})

it("evicts cached workflow reads after an inconclusive 404 verification", async () => {
    mocks.fetchApi
        .mockRejectedValueOnce(Object.assign(new Error("gateway error"), { status: 503 }))
        .mockRejectedValueOnce(Object.assign(new Error("workflow missing"), { status: 404 }))
    const { result, queryClient } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow?.name).toBe("Nightly container"))
    const refetch = result.current.refetch
    const refetchAnalytics = result.current.refetchAnalytics
    mocks.fetchApiJson.mockRejectedValue(Object.assign(new Error("workflow still unavailable"), { status: 404 }))
    act(() => result.current.deleteWorkflow())
    await waitFor(() => expect(result.current.error?.message).toBe("workflow still unavailable"))
    expect(result.current.isWorkflowAvailable).toBe(false)
    const readCount = mocks.fetchApiJson.mock.calls.length
    act(() => { void refetch(); void refetchAnalytics() })
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(readCount)
    expect(queryClient.getQueryData(queryKeys.workflow.detail("w1"))).toBeUndefined()
    expect(mocks.fetchApi).toHaveBeenCalledTimes(2)
    expect(mocks.toast.success).not.toHaveBeenCalled()
})

it.each([
    [404, 404, false, "Deletion unconfirmed: workflow unavailable."],
    [404, 200, true, "Workflow still present. Deletion unconfirmed."],
    [403, 200, true, "Workflow still present. Deletion unconfirmed."],
    [504, 200, true, "Workflow still present. Deletion unconfirmed."],
    [401, 401, false, "Deletion unconfirmed: workflow unavailable."],
    [504, 403, false, "Deletion unconfirmed: workflow unavailable."],
    [503, 500, true, "Could not confirm deletion."],
] as const)("reconciles DELETE %s and scoped GET %s", async (deleteStatus, readStatus, visible, message) => {
    mocks.fetchApi.mockRejectedValueOnce(Object.assign(new Error("delete failed"), { status: deleteStatus }))
    if (readStatus === 200) mocks.fetchApi.mockResolvedValueOnce(new Response("{}"))
    else mocks.fetchApi.mockRejectedValueOnce(Object.assign(new Error("read failed"), { status: readStatus }))
    const reactivated = deleteStatus === 404 && readStatus === 200
    if (reactivated) mocks.workflow = workflow({ terminated_at: "2026-01-02T00:00:00Z" })
    const { result } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow?.name).toBe("Nightly container"))
    if (reactivated) {
        expect(result.current.workflow.terminated_at).toBeTruthy()
        mocks.workflow = workflow({ name: "Reactivated workflow" })
    }
    if (!visible) {
        mocks.fetchApiJson.mockRejectedValue(Object.assign(new Error("still unauthorized"), { status: readStatus }))
    }
    act(() => result.current.deleteWorkflow())
    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(2))
    await waitFor(() => expect(result.current.deleteError).toBeTruthy())
    expect(result.current.isWorkflowAvailable).toBe(visible)
    if (reactivated) {
        await waitFor(() => expect(result.current.workflow?.name).toBe("Reactivated workflow"))
        expect(result.current.workflow.terminated_at).toBeUndefined()
    }
    expect(mocks.toast.error).toHaveBeenCalledWith(message)
    expect(mocks.toast.success).not.toHaveBeenCalled()
})

it.each([true, false])("suppresses late edit and terminate feedback after delete (success=%s)", async (success) => {
    const edit = Promise.withResolvers<Response>()
    const terminate = Promise.withResolvers<Response>()
    const ok = new Response(JSON.stringify({ config_revision: 2 }), { status: 200 })
    mocks.fetchApi.mockReturnValueOnce(edit.promise).mockReturnValueOnce(terminate.promise).mockResolvedValueOnce(ok)
    const { result } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow).toBeTruthy())
    const onSaved = vi.fn()
    act(() => {
        result.current.updateWorkflow({ name: "Renamed", expected_config_revision: 1 } as Parameters<WorkflowDetails["updateWorkflow"]>[0], { onSuccess: onSaved })
        result.current.terminateWorkflow()
    })
    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(2))
    act(() => result.current.deleteWorkflow())
    await waitFor(() => expect(result.current.isWorkflowAvailable).toBe(false))
    await act(async () => {
        if (success) {
            edit.resolve(ok)
            terminate.resolve(ok)
        } else {
            edit.reject(new Error("late edit error"))
            terminate.reject(new Error("late terminate error"))
        }
    })
    await waitFor(() => expect(result.current.isUpdating || result.current.isTerminating).toBe(false))
    expect(onSaved).not.toHaveBeenCalled()
    expect(mocks.toast.success.mock.calls).toEqual([["Workflow deleted"]])
    expect(mocks.toast.error).not.toHaveBeenCalled()
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(1)
})

it("refreshes only the workflow and job families affected by editing", async () => {
    mocks.fetchApi.mockResolvedValue(new Response(JSON.stringify({ config_revision: 2 }), { status: 200 }))
    const { result, queryClient } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow).toBeTruthy())
    const affected = [queryKeys.userAnalytics, queryKeys.workflow.jobs("w1", "", "", ""), queryKeys.job.detail("w1", "pending")]
    const preserved = [queryKeys.workflow.analytics("w1"), queryKeys.workflow.detail("w2"), queryKeys.job.detail("w1", "terminal")]
    for (const key of affected) {
        queryClient.setQueryDefaults(key, { gcTime: Infinity })
        queryClient.setQueryData(key, { status: "PENDING" })
    }
    for (const key of preserved) {
        queryClient.setQueryDefaults(key, { gcTime: Infinity })
        queryClient.setQueryData(key, { status: "COMPLETED" })
    }
    act(() => result.current.updateWorkflow({ name: "Renamed", expected_config_revision: 1 } as Parameters<WorkflowDetails["updateWorkflow"]>[0]))
    await waitFor(() => {
        expect(affected.map((key) => queryClient.getQueryState(key)?.isInvalidated)).toEqual([true, true, true])
    })
    expect(preserved.map((key) => queryClient.getQueryState(key)?.isInvalidated)).toEqual([false, false, false])
})

it("does not start a queued edit refresh after retirement intervenes during cancellation", async () => {
    mocks.fetchApi.mockResolvedValue(new Response(JSON.stringify({ config_revision: 2 }), { status: 200 }))
    const { result, queryClient } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow).toBeTruthy())
    const cancelDone = Promise.withResolvers<void>()
    const cancel = queryClient.cancelQueries.bind(queryClient)
    vi.spyOn(queryClient, "cancelQueries").mockImplementationOnce(async (...args) => {
        await cancel(...args)
        await cancelDone.promise
    })
    act(() => result.current.updateWorkflow({ name: "Renamed", expected_config_revision: 1 } as Parameters<WorkflowDetails["updateWorkflow"]>[0]))
    await waitFor(() => expect(result.current.isUpdating).toBe(false))
    act(() => result.current.deleteWorkflow())
    await waitFor(() => expect(result.current.isWorkflowAvailable).toBe(false))
    await act(async () => { cancelDone.resolve() })
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(1)
})

it("keeps an in-flight delete authoritative across dialog remounts", async () => {
    const pending = Promise.withResolvers<Response>()
    const denied = Object.assign(new Error("session lookup unavailable"), { status: 401 })
    mocks.fetchApi.mockReturnValueOnce(pending.promise).mockRejectedValue(denied)
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    const first = renderHook(() => useWorkflowDetails("w1"), { wrapper })
    await waitFor(() => expect(first.result.current.workflow).toBeTruthy())
    act(() => first.result.current.deleteWorkflow())
    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(1))
    first.unmount()

    const second = renderHook(() => useWorkflowDetails("w1"), { wrapper })
    await waitFor(() => expect(second.result.current.workflow).toBeTruthy())
    expect(second.result.current.isDeleting).toBe(true)
    await act(async () => { second.result.current.deleteWorkflow() })
    await act(async () => { pending.resolve(new Response(null, { status: 204 })) })

    await waitFor(() => expect(second.result.current.isWorkflowAvailable).toBe(false))
    expect(mocks.toast.success.mock.calls).toEqual([["Workflow deleted"]])
    expect(mocks.fetchApi).toHaveBeenCalledTimes(1)
    expect(mocks.toast.error).not.toHaveBeenCalled()
})

it.each(["DELETE", "verification"])("cancels pending %s when the session changes", async (stage) => {
    const pending = Promise.withResolvers<Response>()
    if (stage === "verification") mocks.fetchApi.mockRejectedValueOnce(new TypeError("lost DELETE response"))
    mocks.fetchApi.mockReturnValueOnce(pending.promise)
    const { result, queryClient } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow).toBeTruthy())
    act(() => result.current.deleteWorkflow())
    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(stage === "DELETE" ? 1 : 2))
    const request = mocks.fetchApi.mock.calls.at(-1)?.[2] as RequestInit
    expect(request.signal?.aborted).toBe(false)

    act(() => resetWorkflowSession(queryClient))
    expect(request.signal?.aborted).toBe(true)
    await act(async () => { pending.reject(new Error("old session request closed")) })
    expect(result.current.isWorkflowAvailable).toBe(true)
    expect(mocks.toast.success).not.toHaveBeenCalled()
    expect(mocks.toast.error).not.toHaveBeenCalled()
    expect(mocks.fetchApi).toHaveBeenCalledTimes(stage === "DELETE" ? 1 : 2)
})

it("verifies an ambiguous delete when AbortSignal.any is unavailable", async () => {
    const any = Object.getOwnPropertyDescriptor(AbortSignal, "any")
    Reflect.deleteProperty(AbortSignal, "any")
    try {
        mocks.fetchApi
            .mockRejectedValueOnce(new TypeError("lost DELETE response"))
            .mockRejectedValueOnce(Object.assign(new Error("missing"), { status: 404 }))
        const { result } = renderUseWorkflowDetails()
        await waitFor(() => expect(result.current.workflow).toBeTruthy())
        act(() => result.current.deleteWorkflow())
        await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("Deletion unconfirmed: workflow unavailable."))
        expect(mocks.fetchApi).toHaveBeenCalledTimes(2)
        expect(mocks.fetchApi.mock.calls[1][2].signal.aborted).toBe(false)
    } finally {
        if (any) Object.defineProperty(AbortSignal, "any", any)
    }
})

it("does not defer an offline delete until reconnection", async () => {
    const { result } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow).toBeTruthy())
    mocks.fetchApi.mockRejectedValueOnce(new TypeError("offline"))
        .mockRejectedValueOnce(new TypeError("offline"))
    onlineManager.setOnline(false)
    try {
        act(() => result.current.deleteWorkflow())
        await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("Could not confirm deletion."))
        expect(result.current.isDeleting).toBe(false)
        expect(mocks.fetchApi.mock.calls.map((call) => call[2].method)).toEqual(["DELETE", undefined])

        await act(async () => { onlineManager.setOnline(true) })
        expect(mocks.fetchApi).toHaveBeenCalledTimes(2)
        expect(result.current.isWorkflowAvailable).toBe(true)
    } finally {
        onlineManager.setOnline(true)
    }
})

it("releases the shared delete guard after a stalled write and verification", async () => {
    const started = Promise.withResolvers<AbortSignal>()
    mocks.fetchApi.mockImplementationOnce((_url, _message, { signal }: RequestInit) =>
        new Promise((_resolve, reject) => {
            signal!.addEventListener("abort", () => reject(signal!.reason), { once: true })
            started.resolve(signal!)
        }),
    ).mockResolvedValueOnce(new Response("{}"))
    const { result } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow).toBeTruthy())
    vi.useFakeTimers()
    try {
        act(() => result.current.deleteWorkflow())
        const signal = await started.promise
        await act(async () => { await vi.advanceTimersByTimeAsync(10_010) })
        expect(signal.reason?.name).toBe("TimeoutError")
        expect(mocks.fetchApi.mock.calls[1][2].method).toBeUndefined()
        expect(mocks.toast.error).toHaveBeenCalledWith("Workflow still present. Deletion unconfirmed.")
        expect(result.current.isDeleting).toBe(false)
        mocks.fetchApi.mockResolvedValueOnce(new Response(null, { status: 204 }))
        await act(async () => {
            result.current.deleteWorkflow()
            await vi.advanceTimersByTimeAsync(1)
        })
        expect(mocks.fetchApi.mock.calls[2][2].method).toBe("DELETE")
        expect(mocks.toast.success).toHaveBeenCalledWith("Workflow deleted")
    } finally {
        vi.useRealTimers()
    }
})

it("limits a stalled delete verification to its request budget", async () => {
    const started = Promise.withResolvers<AbortSignal>()
    mocks.fetchApi.mockRejectedValueOnce(new TypeError("lost DELETE response"))
    mocks.fetchApi.mockImplementationOnce((_url, _message, { signal }: RequestInit) =>
        new Promise((_resolve, reject) => {
            started.resolve(signal!)
            signal!.addEventListener("abort", () => reject(signal!.reason), { once: true })
        }),
    )
    const { result } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow).toBeTruthy())
    vi.useFakeTimers()
    try {
        act(() => result.current.deleteWorkflow())
        const signal = await started.promise
        expect(signal.aborted).toBe(false)
        await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
        expect(signal.reason.name).toBe("TimeoutError")
        expect(result.current.isWorkflowAvailable).toBe(true)
        expect(mocks.toast.error).toHaveBeenCalledWith("Could not confirm deletion.")
    } finally {
        vi.useRealTimers()
    }
})

it("restores a temporarily hidden workflow only after its scoped detail read succeeds", async () => {
    const recovery = Promise.withResolvers<Workflow>()
    const denied = Object.assign(new Error("session lookup unavailable"), { status: 401 })
    const { result } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow).toBeTruthy())
    mocks.fetchApi.mockRejectedValueOnce(denied).mockRejectedValueOnce(denied)
    mocks.fetchApiJson.mockReturnValueOnce(recovery.promise).mockRejectedValue(new Error("redundant detail read"))

    act(() => result.current.deleteWorkflow())
    await waitFor(() => expect(result.current.isWorkflowAvailable).toBe(false))
    expect(result.current.workflow).toBeUndefined()
    await act(async () => { recovery.resolve(workflow({ name: "Recovered workflow" })) })
    await waitFor(() => expect(result.current.workflow?.name).toBe("Recovered workflow"))
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2)
})

it.each(["pending", "failed"] as const)(
    "keeps cached fields paired with their config_revision while the post-edit refresh is %s",
    async (refreshOutcome) => {
        const { result, queryClient } = renderUseWorkflowDetails()
        await waitFor(() => expect(result.current.workflow?.config_revision).toBe(1))
        const listKey = queryKeys.workflows.list("", "", "", "")
        queryClient.setQueryDefaults(listKey, { gcTime: Infinity })
        queryClient.setQueryData(listKey, { workflows: [workflow()] })

        // The PUT returns only the revision it produced. Until the
        // refresh GET lands, the cache must keep the pre-save fields
        // paired with the pre-save revision: adopting the new
        // revision onto the old fields would let an editor opened
        // from this cache submit the old configuration under a valid
        // revision, which the server guard cannot tell from intent.
        const refresh = Promise.withResolvers<Workflow>()
        mocks.fetchApiJson.mockReturnValue(refresh.promise)
        mocks.fetchApi.mockResolvedValue(new Response(JSON.stringify({ config_revision: 2 }), { status: 200 }))
        const onSuccess = vi.fn()
        act(() => {
            result.current.updateWorkflow(
                { name: "Renamed", schedule: { cron_expression: "0 9 * * *", timezone: "UTC" }, expected_config_revision: 1 } as Parameters<WorkflowDetails["updateWorkflow"]>[0],
                { onSuccess },
            )
        })

        // The caller still learns the produced revision immediately.
        await waitFor(() => expect(onSuccess).toHaveBeenCalledWith(2))
        expect(queryClient.getQueryData<Workflow>(queryKeys.workflow.detail("w1"))).toEqual(workflow())
        expect(queryClient.getQueryData<{ workflows: Workflow[] }>(listKey)?.workflows).toEqual([workflow()])
        const [, , init] = mocks.fetchApi.mock.calls[0] as [string, string, RequestInit]
        expect(init.method).toBe("PUT")
        expect(JSON.parse(String(init.body))).toMatchObject({
            schedule: { cron_expression: "0 9 * * *" },
            expected_config_revision: 1,
        })
        expect(mocks.toast.success).toHaveBeenCalledWith("Workflow updated")

        if (refreshOutcome === "failed") {
            await act(async () => {
                refresh.reject(new Error("failed to fetch workflow details: offline"))
            })
            await waitFor(() => expect(result.current.error?.message).toBe("failed to fetch workflow details: offline"))
            // A failed refresh leaves the consistent pre-save snapshot
            // in place, never the new revision over the old fields.
            expect(queryClient.getQueryData<Workflow>(queryKeys.workflow.detail("w1"))).toEqual(workflow())
            expect(queryClient.getQueryData<{ workflows: Workflow[] }>(listKey)?.workflows).toEqual([workflow()])
            return
        }

        const saved = workflow({
            name: "Renamed",
            schedule: { cron_expression: "0 9 * * *", timezone: "UTC" },
            updated_at: "2026-01-03T00:00:00Z",
            config_revision: 2,
        })
        await act(async () => {
            refresh.resolve(saved)
        })
        // The refresh replaces fields and revision together.
        await waitFor(() => expect(result.current.workflow).toEqual(saved))
    },
)

it.each([true, false])("routes a stale-revision 409 to the conflict handler when one is given (handled=%s)", async (handled) => {
    const conflict = Object.assign(new Error("failed to update workflow: configuration changed"), { status: 409 })
    mocks.fetchApi.mockRejectedValue(conflict)
    const { result, queryClient } = renderUseWorkflowDetails()
    await waitFor(() => expect(result.current.workflow?.config_revision).toBe(1))

    const onSuccess = vi.fn()
    const onConflict = vi.fn()
    act(() => {
        result.current.updateWorkflow(
            { name: "Renamed", expected_config_revision: 1 } as Parameters<WorkflowDetails["updateWorkflow"]>[0],
            handled ? { onSuccess, onConflict } : { onSuccess },
        )
    })

    await waitFor(() => expect(result.current.isUpdating).toBe(false))
    if (handled) {
        // The caller owns the overwrite/reload choice; no generic toast.
        expect(onConflict).toHaveBeenCalledWith(conflict)
        expect(mocks.toast.error).not.toHaveBeenCalled()
    } else {
        expect(onConflict).not.toHaveBeenCalled()
        expect(mocks.toast.error).toHaveBeenCalledWith(conflict.message)
    }
    expect(onSuccess).not.toHaveBeenCalled()
    expect(mocks.toast.success).not.toHaveBeenCalled()
    // Nothing was applied and the cache keeps the loaded revision.
    expect(queryClient.getQueryData<Workflow>(queryKeys.workflow.detail("w1"))?.config_revision).toBe(1)
})
