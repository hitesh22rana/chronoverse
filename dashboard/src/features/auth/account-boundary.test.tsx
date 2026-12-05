// @vitest-environment jsdom
import { act, render, screen } from "@testing-library/react"
import { useQueryClient, type QueryClient } from "@tanstack/react-query"
import { StrictMode } from "react"
import { expect, it, vi } from "vitest"

import { notificationStore } from "@/features/notifications/notification-reconciliation"
import { queryKeys } from "@/lib/api/query-keys"
import { AccountBoundary } from "./account-boundary"
import { bootstrapAccount } from "./account-coordination"

it("cancels the detached account's User recovery on route exit", async () => {
    localStorage.clear()
    sessionStorage.clear()
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", {
        locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() },
    })
    const response = Promise.withResolvers<Response>()
    const user = { email: "first@example.test", notification_preference: "ALL" }
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json(user))
        .mockImplementationOnce(() => response.promise)
        .mockResolvedValueOnce(Response.json({ ...user, notification_preference: "ALERTS" }))
    vi.stubGlobal("fetch", requests)

    let client: QueryClient | undefined
    function Protected() {
        client = useQueryClient()
        return <span>Protected dashboard</span>
    }

    await bootstrapAccount()
    const page = render(<StrictMode><AccountBoundary><Protected /></AccountBoundary></StrictMode>)
    try {
        await screen.findByText("Protected dashboard")
        const store = notificationStore(client!)
        const recovery = store.retry()
        const signal = requests.mock.calls[1][1]?.signal
        expect(store.snapshot().user).toEqual(user)
        expect(signal?.aborted).toBe(false)

        await act(async () => page.unmount())
        expect(signal?.aborted).toBe(true)
        await act(async () => {
            response.resolve(Response.json({ ...user, email: "replacement@example.test" }))
            await recovery
        })
        expect(store.snapshot().user).toBeUndefined()
        expect(client?.getQueryData(queryKeys.user)).toBeUndefined()

        const reopened = render(<AccountBoundary><Protected /></AccountBoundary>)
        try {
            expect(screen.queryByText("Protected dashboard")).toBeNull()
            await screen.findByText("Protected dashboard")
            expect(requests).toHaveBeenCalledTimes(3)
            expect(client?.getQueryData(queryKeys.user)).toEqual({ ...user, notification_preference: "ALERTS" })
        } finally {
            reopened.unmount()
        }
    } finally {
        page.unmount()
        vi.unstubAllGlobals()
    }
})
