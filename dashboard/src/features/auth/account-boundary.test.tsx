// @vitest-environment jsdom
import { act, render, screen } from "@testing-library/react"
import { useQueryClient, type QueryClient } from "@tanstack/react-query"
import { StrictMode } from "react"
import { expect, it, vi } from "vitest"

import { notificationStore } from "@/features/notifications/notification-reconciliation"
import { queryKeys } from "@/lib/api/query-keys"
import { AccountBoundary } from "./account-boundary"
import { bootstrapAccount } from "./account-coordination"

const navigation = vi.hoisted(() => ({ path: "/", search: "" }))
vi.mock("next/navigation", () => ({
    usePathname: () => navigation.path,
    useSearchParams: () => new URLSearchParams(navigation.search),
}))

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

it("offers no recovery action while the account is still being verified", async () => {
    vi.resetModules()
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", {
        locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() },
    })
    const pending = Promise.withResolvers<Response>()
    vi.stubGlobal("fetch", vi.fn(() => pending.promise))
    const { AccountBoundary } = await import("./account-boundary")
    const page = render(<AccountBoundary><span>Protected dashboard</span></AccountBoundary>)
    try {
        await screen.findByText(/Verifying your account/)
        expect(screen.queryByRole("link", { name: "Reconnect" })).toBeNull()
        expect(screen.queryByRole("link", { name: "Sign in" })).toBeNull()
    } finally {
        await act(async () => page.unmount())
    }
})

it.each([
    [401, "You are signed out", "Sign in", "/login"],
    [503, "The account could not be verified", "Reconnect", "/login?reconnect=1"],
    [null, "Reconnect to verify your account", "Reconnect", "/login?reconnect=1"],
    ["peer", "Continue to load the current account", "Reconnect", "/login?reconnect=1"],
] as const)("shows the account recovery route for verification outcome %s", async (status, message, label, href) => {
    vi.resetModules()
    localStorage.clear()
    sessionStorage.clear()
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() } })
    if (status === null) localStorage.setItem("chronoverse.account", JSON.stringify({ token: "locked", phase: "locked" }))
    if (status === "peer") {
        sessionStorage.setItem("chronoverse.account.seen", "previous")
        localStorage.setItem("chronoverse.account", JSON.stringify({ token: "replacement", phase: "bootstrap-eligible" }))
    }
    const fetch = vi.fn<typeof globalThis.fetch>()
        .mockResolvedValueOnce(new Response(null, { status: typeof status === "number" ? status : 500 }))
        .mockResolvedValueOnce(Response.json({ email: "verified@example.test" }))
    vi.stubGlobal("fetch", fetch)
    const { AccountBoundary } = await import("./account-boundary")
    const click = vi.fn()
    const page = render(<AccountBoundary><button onClick={click}>Protected action</button></AccountBoundary>)
    try {
        await screen.findByText(new RegExp(message))
        expect(screen.getByRole("link", { name: label }).getAttribute("href")).toBe(href)
        expect(screen.queryByRole("button", { name: "Protected action" })).toBeNull()
        if (status === 503) {
            await act(async () => screen.getByRole("button", { name: "Continue" }).click())
            const action = await screen.findByRole("button", { name: "Protected action" })
            await act(async () => action.click())
            expect(click).toHaveBeenCalledOnce()
            localStorage.removeItem("chronoverse.account")
            await act(async () => action.click())
            expect(screen.queryByRole("button", { name: "Protected action" })).toBeNull()
            expect(click).toHaveBeenCalledOnce()
        } else if (status === "peer") {
            expect(screen.getByRole("button", { name: "Continue" })).toBeTruthy()
            expect(fetch).not.toHaveBeenCalled()
        } else {
            expect(screen.queryByRole("button", { name: "Continue" })).toBeNull()
        }
    } finally {
        await act(async () => page.unmount())
        vi.unstubAllGlobals()
    }
})

it("retries the confirmed account after a failed verification", async () => {
    vi.resetModules()
    localStorage.clear()
    sessionStorage.clear()
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() } })
    localStorage.setItem("chronoverse.account", JSON.stringify({ token: "peer", phase: "bootstrap-eligible" }))
    sessionStorage.setItem("chronoverse.account.continue", "peer")
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(new Response("unavailable", { status: 503 }))
        .mockResolvedValueOnce(Response.json({ email: "peer@example.test" }))
    vi.stubGlobal("fetch", requests)
    const { AccountBoundary } = await import("./account-boundary")
    const page = render(<AccountBoundary><span>Protected dashboard</span></AccountBoundary>)
    try {
        const continueButton = await screen.findByRole("button", { name: "Continue" })
        expect(requests).not.toHaveBeenCalled()
        await act(async () => continueButton.click())
        await screen.findByText("Couldn't verify your account")
        expect(requests).toHaveBeenCalledOnce()

        await act(async () => screen.getByRole("button", { name: "Try again" }).click())
        await screen.findByText("Protected dashboard")
        expect(requests).toHaveBeenCalledTimes(2)
    } finally {
        await act(async () => page.unmount())
        vi.unstubAllGlobals()
    }
})

it("keeps the retry action after returning to a failed confirmed account", async () => {
    vi.resetModules()
    localStorage.clear()
    sessionStorage.clear()
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() } })
    localStorage.setItem("chronoverse.account", JSON.stringify({ token: "peer", phase: "bootstrap-eligible" }))
    sessionStorage.setItem("chronoverse.account.continue", "peer")
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(new Response("unavailable", { status: 503 }))
        .mockResolvedValueOnce(Response.json({ email: "peer@example.test" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    const dispose = coordinator.enableAccountCoordination()
    const { AccountBoundary } = await import("./account-boundary")
    const page = render(<AccountBoundary><span>Protected dashboard</span></AccountBoundary>)
    try {
        await act(async () => screen.getByRole("button", { name: "Continue" }).click())
        await screen.findByText("Couldn't verify your account")
        await act(async () => {
            window.dispatchEvent(new PageTransitionEvent("pageshow"))
        })

        await act(async () => screen.getByRole("button", { name: "Try again" }).click())
        await screen.findByText("Protected dashboard")
        expect(requests).toHaveBeenCalledTimes(2)
    } finally {
        dispose()
        await act(async () => page.unmount())
        vi.unstubAllGlobals()
    }
})

it("retries the confirmed token after the account lock times out", async () => {
    vi.resetModules()
    localStorage.clear()
    sessionStorage.clear()
    vi.stubGlobal("isSecureContext", true)
    let lockCalls = 0
    vi.stubGlobal("navigator", {
        locks: { request: async (_name: string, _options: unknown, run: () => unknown) => {
            lockCalls++
            if (lockCalls === 2) throw new DOMException("Account operation timed out. Try again.", "TimeoutError")
            return run()
        } },
    })
    localStorage.setItem("chronoverse.account", JSON.stringify({ token: "peer", phase: "bootstrap-eligible" }))
    sessionStorage.setItem("chronoverse.account.continue", "peer")
    const requests = vi.fn<typeof fetch>(async () => Response.json({ email: "peer@example.test" }))
    vi.stubGlobal("fetch", requests)
    const { AccountBoundary } = await import("./account-boundary")
    const page = render(<AccountBoundary><span>Protected dashboard</span></AccountBoundary>)
    try {
        await act(async () => screen.getByRole("button", { name: "Continue" }).click())
        await screen.findByText("Couldn't verify your account")
        expect(requests).not.toHaveBeenCalled()

        await act(async () => screen.getByRole("button", { name: "Try again" }).click())
        await screen.findByText("Protected dashboard")
        expect(requests).toHaveBeenCalledOnce()
    } finally {
        await act(async () => page.unmount())
        vi.unstubAllGlobals()
    }
})

it("offers reconnection while another tab is still changing the account", async () => {
    vi.resetModules()
    localStorage.clear()
    sessionStorage.clear()
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() } })
    localStorage.setItem("chronoverse.account", JSON.stringify({ token: "current", phase: "bootstrap-eligible" }))
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({ email: "first@example.test" })))
    const coordinator = await import("./account-coordination")
    const dispose = coordinator.enableAccountCoordination()
    const { AccountBoundary } = await import("./account-boundary")
    const page = render(<AccountBoundary><span>Protected dashboard</span></AccountBoundary>)
    try {
        await screen.findByText("Protected dashboard")
        localStorage.setItem("chronoverse.account", JSON.stringify({ token: "replacement", phase: "pending" }))
        await act(async () => {
            window.dispatchEvent(new StorageEvent("storage", { key: "chronoverse.account" }))
        })

        expect(screen.queryByText("Protected dashboard")).toBeNull()
        expect(screen.getByRole("link", { name: "Reconnect" }).getAttribute("href")).toBe("/login?reconnect=1")
    } finally {
        dispose()
        await act(async () => page.unmount())
        vi.unstubAllGlobals()
    }
})

it("announces verification outside the busy region and restores focus on failure", async () => {
    vi.resetModules()
    localStorage.clear()
    sessionStorage.clear()
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() } })
    const pending = Promise.withResolvers<Response>()
    vi.stubGlobal("fetch", vi.fn<typeof globalThis.fetch>()
        .mockResolvedValueOnce(new Response(null, { status: 500 }))
        .mockImplementationOnce(() => pending.promise))
    const { AccountBoundary } = await import("./account-boundary")
    const page = render(<AccountBoundary><span>Protected dashboard</span></AccountBoundary>)
    try {
        const heading = await screen.findByRole("heading", { name: "Couldn't verify your account" })
        expect(document.activeElement).not.toBe(heading)

        await act(async () => screen.getByRole("button", { name: "Try again" }).click())
        expect(screen.getByRole("status").textContent).toBe("Verifying your account")

        await act(async () => {
            pending.resolve(new Response(null, { status: 500 }))
        })
        const restored = await screen.findByRole("heading", { name: "Couldn't verify your account" })
        expect(document.activeElement).toBe(restored)
    } finally {
        await act(async () => page.unmount())
        vi.unstubAllGlobals()
    }
})

it("moves focus to the signed-out heading when a protected request expires the account", async () => {
    vi.resetModules()
    localStorage.clear()
    sessionStorage.clear()
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() } })
    localStorage.setItem("chronoverse.account", JSON.stringify({ token: "current", phase: "bootstrap-eligible" }))
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({ email: "first@example.test" })))
    const coordinator = await import("./account-coordination")
    const dispose = coordinator.enableAccountCoordination()
    const { AccountBoundary } = await import("./account-boundary")
    const page = render(<AccountBoundary><button type="button">Protected action</button></AccountBoundary>)
    try {
        const action = await screen.findByRole("button", { name: "Protected action" })
        action.focus()
        expect(document.activeElement).toBe(action)

        await act(async () => coordinator.expireAccount(coordinator.accountView().account))

        const heading = await screen.findByRole("heading", { name: "You're signed out" })
        expect(document.activeElement).toBe(heading)
    } finally {
        dispose()
        await act(async () => page.unmount())
        vi.unstubAllGlobals()
    }
})

it.each([
    ["/", "?cursor=browser-back&query=keep"],
    ["/", "?query=keep"],
    ["/workflows/fixture", "?cursor=jobs-page"],
])("resets the first workflow list cursor after adoption at %s%s", async (path, search) => {
    vi.resetModules()
    localStorage.clear()
    sessionStorage.clear()
    sessionStorage.setItem("chronoverse.account.seen", "previous")
    localStorage.setItem("chronoverse.account", JSON.stringify({ token: "replacement", phase: "bootstrap-eligible" }))
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() } })
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({ email: "replacement@example.test" })))
    const { AccountBoundary } = await import("./account-boundary")
    navigation.path = path
    navigation.search = "?cursor=old&query=keep"
    history.replaceState(null, "", path + search)
    const dashboard = <AccountBoundary><span>Protected dashboard</span></AccountBoundary>
    let page = render(dashboard)
    let Boundary = AccountBoundary
    try {
        const button = await screen.findByRole("button", { name: "Continue" })
        await act(async () => button.click())
        if (path === "/") {
            expect(location.search).toBe("?query=keep")
            expect(screen.queryByText("Protected dashboard")).toBeNull()
        } else {
            expect(location.search).toBe(search)
            expect(screen.getByText("Protected dashboard")).toBeTruthy()

            // A document reload on the detail route must keep the first-list reset armed.
            await act(async () => page.unmount())
            vi.resetModules()
            Boundary = (await import("./account-boundary")).AccountBoundary
            page = render(<Boundary><span>Protected dashboard</span></Boundary>)
            await screen.findByText("Protected dashboard")
        }

        await act(async () => {
            history.replaceState(null, "", "/workflows/fixture?cursor=jobs-page")
            window.dispatchEvent(new PopStateEvent("popstate"))
        })
        expect(location.search).toBe("?cursor=jobs-page")

        await act(async () => {
            history.replaceState(null, "", "/?cursor=another-old-page&query=keep")
            window.dispatchEvent(new PopStateEvent("popstate"))
        })
        expect(location.search).toBe("?query=keep")
        navigation.path = "/"
        navigation.search = "?cursor=another-old-page&query=keep"
        page.rerender(<Boundary><span>Protected dashboard</span></Boundary>)
        expect(screen.queryByText("Protected dashboard")).toBeNull()

        navigation.search = "?query=keep"
        page.rerender(<Boundary><span>Protected dashboard</span></Boundary>)
        expect(screen.getByText("Protected dashboard")).toBeTruthy()

        navigation.path = "/workflows/fixture"
        page.rerender(<Boundary><span>Protected dashboard</span></Boundary>)
        navigation.path = "/"
        navigation.search = "?cursor=old&query=keep"
        page.rerender(<Boundary><span>Protected dashboard</span></Boundary>)
        expect(screen.getByText("Protected dashboard")).toBeTruthy()
        await act(async () => {
            history.replaceState(null, "", "/" + navigation.search)
            window.dispatchEvent(new PopStateEvent("popstate"))
        })
        expect(location.search).toBe(navigation.search)
    } finally {
        await act(async () => page.unmount())
        navigation.path = "/"
        navigation.search = ""
        history.replaceState(null, "", "/")
        vi.unstubAllGlobals()
    }
})
