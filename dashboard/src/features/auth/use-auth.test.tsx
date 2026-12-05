// @vitest-environment jsdom
import { notificationStore } from "@/features/notifications/notification-reconciliation"
import { webcrypto } from "node:crypto"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, renderHook, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { ReactNode } from "react"

import { apiEndpoints } from "@/lib/api/endpoints"
import { queryKeys } from "@/lib/api/query-keys"
import type { User } from "@/features/users/types"
import { useAuth } from "./use-auth"
import * as coordinator from "./account-coordination"

const router = vi.hoisted(() => ({ push: vi.fn(), replace: vi.fn(), refresh: vi.fn() }))
const toastMock = vi.hoisted(() => ({ error: vi.fn() }))
// useAuth only needs useRouter from next/navigation.
vi.mock("next/navigation", () => ({ useRouter: () => router }))
vi.mock("sonner", () => ({ toast: toastMock }))

const credentials = { email: "person@example.com", password: "Orchid!River!Lighthouse!9" }
const user: User = {
    email: "previous@example.com",
    notification_preference: "ALL",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
}
const clients: QueryClient[] = []
const fetchMock = vi.fn<typeof fetch>()

beforeEach(() => {
    vi.clearAllMocks()
    // clearAllMocks leaves queued mockImplementationOnce entries in place.
    fetchMock.mockReset()
    vi.stubGlobal("crypto", webcrypto)
    vi.stubGlobal("fetch", fetchMock)
    document.cookie = "csrf=csrf-token"
    fetchMock.mockImplementation(async () => new Response(null, { status: 204 }))
})

afterEach(() => {
    cleanup()
    clients.splice(0).forEach((client) => client.clear())
    document.cookie = "csrf=; max-age=0"
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
})

function mount() {
    const client = new QueryClient({ defaultOptions: { mutations: { retry: false }, queries: { retry: false, gcTime: Infinity } } })
    clients.push(client)
    client.setQueryData(queryKeys.user, user)
    // Catch cleanup that removes the user but leaves other account data cached.
    client.setQueryData(queryKeys.workflows.list("", "", "", "", "", ""), { workflows: [] })
    const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>
    return { ...renderHook(() => useAuth(), { wrapper }), client }
}

function request(index = 0) {
    const [url, options] = fetchMock.mock.calls[index]
    return { url, ...options, headers: new Headers(options?.headers) }
}

it("posts login credentials with CSRF and cookies, then clears account data and navigates", async () => {
    const { result, client } = mount()
    act(() => result.current.login(credentials))
    await waitFor(() => expect(router.push).toHaveBeenCalledWith("/"))
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(request()).toMatchObject({ url: apiEndpoints.auth.login, method: "POST", credentials: "include", body: JSON.stringify(credentials) })
    expect(request().headers.get("X-CSRF-Token")).toBe("csrf-token")
    expect(client.getQueryCache().getAll()).toEqual([])
    expect(router.replace).not.toHaveBeenCalled()
    expect(toastMock.error).not.toHaveBeenCalled()
})

it("keeps the account and route on login rejection without exposing credentials", async () => {
    fetchMock.mockImplementation(async () => new Response("credentials rejected", { status: 401 }))
    const { result, client } = mount()
    act(() => result.current.login(credentials))
    await waitFor(() => expect(toastMock.error).toHaveBeenCalledWith("failed to login: credentials rejected"))
    expect(client.getQueryData(queryKeys.user)).toEqual(user)
    expect(router.push).not.toHaveBeenCalled()
    expect(JSON.stringify(toastMock.error.mock.calls)).not.toContain(credentials.password)
})

it.each([true, false])("logout redirects and refreshes even when the request succeeds=%s", async (success) => {
    fetchMock.mockImplementation(async () => new Response(success ? null : "session expired", { status: success ? 204 : 500 }))
    const { result, client } = mount()
    act(() => result.current.logout())
    await waitFor(() => expect(router.refresh).toHaveBeenCalledTimes(1))
    expect(router.replace).toHaveBeenCalledExactlyOnceWith("/login")
    expect(router.push).not.toHaveBeenCalled()
    expect(request()).toMatchObject({ url: apiEndpoints.auth.logout, method: "POST", credentials: "include" })
    expect(request().body).toBeUndefined()
    expect(client.getQueryCache().getAll()).toEqual([])
    if (success) expect(toastMock.error).not.toHaveBeenCalled()
    else expect(toastMock.error).toHaveBeenCalledExactlyOnceWith("failed to logout: session expired")
})

it("reuses failed signup identity, rotates changed credentials, and resets after success", async () => {
    fetchMock.mockResolvedValueOnce(new Response("retry later", { status: 503 }))
    const { result, client } = mount()
    act(() => result.current.signup(credentials))
    await waitFor(() => expect(toastMock.error).toHaveBeenCalledTimes(1))
    const firstKey = request().headers.get("Idempotency-Key")
    expect(firstKey).toBeTruthy()
    expect(request()).toMatchObject({ url: apiEndpoints.auth.signup, method: "POST", credentials: "include", body: JSON.stringify(credentials) })
    expect(client.getQueryData(queryKeys.user)).toEqual(user)
    act(() => result.current.signup(credentials))
    await waitFor(() => expect(router.push).toHaveBeenCalledTimes(1))
    expect(request(1).headers.get("Idempotency-Key")).toBe(firstKey)
    expect(client.getQueryCache().getAll()).toEqual([])
    act(() => result.current.signup(credentials))
    await waitFor(() => expect(router.push).toHaveBeenCalledTimes(2))
    expect(request(2).headers.get("Idempotency-Key")).not.toBe(firstKey)
    fetchMock.mockResolvedValueOnce(new Response("retry later", { status: 503 }))
    act(() => result.current.signup(credentials))
    await waitFor(() => expect(toastMock.error).toHaveBeenCalledTimes(2))
    const failedKey = request(3).headers.get("Idempotency-Key")
    act(() => result.current.signup({ ...credentials, password: "Different!Secret!9" }))
    await waitFor(() => expect(router.push).toHaveBeenCalledTimes(3))
    expect(request(4).headers.get("Idempotency-Key")).not.toBe(failedKey)
    expect(JSON.stringify(toastMock.error.mock.calls)).not.toContain(credentials.password)
})

it.each([new Error("digest unavailable"), "digest unavailable"])("does not submit credentials if fingerprinting rejects: %s", async (failure) => {
    vi.stubGlobal("crypto", { subtle: { digest: vi.fn().mockRejectedValue(failure) } })
    const { result, client } = mount()
    act(() => result.current.signup(credentials))
    await waitFor(() => expect(toastMock.error).toHaveBeenCalledExactlyOnceWith(failure instanceof Error ? failure.message : "failed to prepare signup"))
    expect(fetchMock).not.toHaveBeenCalled()
    expect(client.getQueryData(queryKeys.user)).toEqual(user)
    expect(router.push).not.toHaveBeenCalled()
    expect(JSON.stringify(toastMock.error.mock.calls)).not.toContain(credentials.password)
})

it("an older signup success neither navigates nor consumes a newer failed attempt", async () => {
    let finishFirst!: (_response: Response) => void
    fetchMock.mockImplementationOnce(() => new Promise<Response>((resolve) => { finishFirst = resolve }))
    fetchMock.mockResolvedValueOnce(new Response("retry later", { status: 503 }))
    const { result } = mount()
    act(() => result.current.signup(credentials))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    const newerCredentials = { ...credentials, email: "new@example.com" }
    act(() => result.current.signup(newerCredentials))
    await waitFor(() => expect(toastMock.error).toHaveBeenCalledTimes(1))
    const newerKey = request(1).headers.get("Idempotency-Key")
    expect(newerKey).not.toBe(request().headers.get("Idempotency-Key"))
    await act(async () => finishFirst(new Response(null, { status: 204 })))
    expect(router.push).not.toHaveBeenCalled()
    act(() => result.current.signup(newerCredentials))
    await waitFor(() => expect(router.push).toHaveBeenCalledTimes(1))
    expect(request(2).headers.get("Idempotency-Key")).toBe(newerKey)
})

it("keeps login pending and account data intact until the server responds", async () => {
    let respond!: (_response: Response) => void
    fetchMock.mockImplementationOnce(() => new Promise<Response>((resolve) => { respond = resolve }))
    const { result, client } = mount()
    act(() => result.current.login(credentials))
    await waitFor(() => expect(result.current.isLoginLoading).toBe(true))
    expect(client.getQueryData(queryKeys.user)).toEqual(user)
    expect(router.push).not.toHaveBeenCalled()
    await act(async () => respond(new Response(null, { status: 204 })))
    await waitFor(() => expect(result.current.isLoginLoading).toBe(false))
    expect(router.push).toHaveBeenCalledExactlyOnceWith("/")
})

it("keeps logout pending and the cached user until the server responds", async () => {
    let respond!: (_response: Response) => void
    fetchMock.mockImplementationOnce(() => new Promise<Response>((resolve) => { respond = resolve }))
    const { result, client } = mount()
    act(() => result.current.logout())
    await waitFor(() => expect(result.current.isLogoutLoading).toBe(true))
    expect(client.getQueryData(queryKeys.user)).toEqual(user)
    expect(router.replace).not.toHaveBeenCalled()
    expect(router.refresh).not.toHaveBeenCalled()
    await act(async () => respond(new Response(null, { status: 204 })))
    await waitFor(() => expect(result.current.isLogoutLoading).toBe(false))
    expect(router.replace).toHaveBeenCalledExactlyOnceWith("/login")
    expect(router.refresh).toHaveBeenCalledTimes(1)
    expect(client.getQueryCache().getAll()).toEqual([])
})

it("keeps signup pending and the cached user until the server responds", async () => {
    let respond!: (_response: Response) => void
    fetchMock.mockImplementationOnce(() => new Promise<Response>((resolve) => { respond = resolve }))
    const { result, client } = mount()
    // Fingerprinting resolves before mutate, so pending starts once the request is in flight.
    act(() => result.current.signup(credentials))
    expect(result.current.isSignupLoading).toBe(false)
    await waitFor(() => expect(result.current.isSignupLoading).toBe(true))
    expect(client.getQueryData(queryKeys.user)).toEqual(user)
    expect(router.push).not.toHaveBeenCalled()
    await act(async () => respond(new Response(null, { status: 204 })))
    await waitFor(() => expect(result.current.isSignupLoading).toBe(false))
    expect(router.push).toHaveBeenCalledExactlyOnceWith("/")
    expect(client.getQueryCache().getAll()).toEqual([])
})

it.each([
    { crypto: {}, message: "secure signup retry identification is unavailable" },
    { crypto: { subtle: webcrypto.subtle }, message: "secure idempotency key generation is unavailable" },
])("fails safely when signup cryptography is unavailable: $message", async ({ crypto, message }) => {
    vi.stubGlobal("crypto", crypto)
    const { result } = mount()
    act(() => result.current.signup(credentials))
    await waitFor(() => expect(toastMock.error).toHaveBeenCalledExactlyOnceWith(message))
    expect(fetchMock).not.toHaveBeenCalled()
    expect(router.push).not.toHaveBeenCalled()
})

it.each([400, 403, 429])("keeps local account recovery when logout is rejected with %i", async (status) => {
    fetchMock.mockResolvedValueOnce(new Response("csrf rejected", { status }))
    const { result, client } = mount()
    const session = notificationStore(client).snapshot().session
    act(() => result.current.logout())
    await waitFor(() => expect(toastMock.error).toHaveBeenCalledWith("failed to logout: csrf rejected"))
    expect(session.aborted).toBe(false)
    expect(client.getQueryData(queryKeys.user)).toEqual(user)
    expect(router.replace).not.toHaveBeenCalled()
    expect(router.refresh).not.toHaveBeenCalled()
})


it.each(["login", "signup", "logout"] as const)("routes %s through the cookie coordinator and checks the resulting token", async (kind) => {
    vi.spyOn(coordinator, "accountCoordinationEnabled").mockReturnValue(true)
    vi.spyOn(coordinator, "captureAccountIntent").mockReturnValue("submitted")
    const eligible = vi.spyOn(coordinator, "accountIntentIsCurrent").mockReturnValue(true)
    const command = vi.spyOn(coordinator, "accountCommand").mockImplementation(async (_kind, _expected, _init, current, started) => {
        expect(current()).toBe(true)
        started?.("replacement")
        if (kind === "logout") throw new Error("Revocation could not be confirmed.")
    })
    const { result } = mount()

    act(() => {
        if (kind === "logout") result.current.logout()
        else result.current[kind](credentials)
    })
    if (kind === "logout") {
        await waitFor(() => expect(router.replace).toHaveBeenCalledExactlyOnceWith("/login?reconnect=1"))
        expect(toastMock.error).toHaveBeenCalledWith("Revocation could not be confirmed.")
    } else {
        await waitFor(() => expect(router.push).toHaveBeenCalledExactlyOnceWith("/"))
        expect(command.mock.calls[0][2].body).toBe(JSON.stringify(credentials))
    }
    expect(command.mock.calls[0].slice(0, 2)).toEqual([kind, "submitted"])
    expect(eligible).toHaveBeenLastCalledWith("replacement")
    expect(fetchMock).not.toHaveBeenCalled()
})

it.each([new Error("Storage blocked"), "blocked"])("reports a coordination prerequisite failure without sending credentials", (reason) => {
    vi.spyOn(coordinator, "accountCoordinationEnabled").mockReturnValue(true)
    vi.spyOn(coordinator, "captureAccountIntent").mockImplementation(() => { throw reason })
    const { result } = mount()

    act(() => result.current.login(credentials))

    expect(toastMock.error).toHaveBeenCalledWith(reason instanceof Error ? reason.message : "Dashboard account coordination is unavailable.")
    expect(fetchMock).not.toHaveBeenCalled()
})

it("ignores a saved logout callback after account replacement", () => {
    const current = vi.spyOn(coordinator, "accountIsCurrent").mockReturnValue(false)
    const preparation = vi.spyOn(coordinator, "captureAccountIntent")
    const { result } = mount()

    act(() => result.current.logout())

    expect(current).toHaveBeenCalled()
    expect(preparation).not.toHaveBeenCalled()
    expect(fetchMock).not.toHaveBeenCalled()
})

it.each([
    ["login", true], ["login", false], ["signup", false], ["logout", false],
] as const)("ignores a retired %s settlement (success=%s)", async (kind, success) => {
    vi.spyOn(coordinator, "accountCoordinationEnabled").mockReturnValue(true)
    vi.spyOn(coordinator, "captureAccountIntent").mockReturnValue("origin")
    const eligible = vi.spyOn(coordinator, "accountIntentIsCurrent").mockReturnValue(true)
    const response = Promise.withResolvers<void>()
    const command = vi.spyOn(coordinator, "accountCommand").mockReturnValue(response.promise)
    const { result, client } = mount()

    act(() => {
        if (kind === "logout") result.current.logout()
        else result.current[kind](credentials)
    })
    await waitFor(() => expect(command).toHaveBeenCalledTimes(1))
    eligible.mockReturnValue(false)
    await act(async () => {
        if (success) response.resolve()
        else response.reject(new Error("Retired command"))
    })

    expect(router.push).not.toHaveBeenCalled()
    expect(router.replace).not.toHaveBeenCalled()
    expect(toastMock.error).not.toHaveBeenCalled()
    expect(client.getQueryData(queryKeys.user)).toEqual(user)
})

it.each(["signup", "logout"] as const)("does not dispatch %s when coordination prerequisites fail", (kind) => {
    vi.spyOn(coordinator, "accountCoordinationEnabled").mockReturnValue(true)
    vi.spyOn(coordinator, "captureAccountIntent").mockImplementation(() => { throw new Error("Storage blocked") })
    const { result } = mount()

    act(() => {
        if (kind === "logout") result.current.logout()
        else result.current.signup(credentials)
    })

    expect(toastMock.error).toHaveBeenCalledExactlyOnceWith("Storage blocked")
    expect(fetchMock).not.toHaveBeenCalled()
})

it.each([true, false])("does not submit a signup or show a digest error after leaving its form (digest succeeds=%s)", async (success) => {
    const digest = Promise.withResolvers<ArrayBuffer>()
    vi.stubGlobal("crypto", { ...webcrypto, subtle: { digest: () => digest.promise } })
    const { result, unmount } = mount()
    act(() => result.current.signup(credentials))
    unmount()

    await act(async () => {
        if (success) digest.resolve(new Uint8Array([1, 2, 3]).buffer)
        else digest.reject(new Error("Digest failed"))
    })

    expect(fetchMock).not.toHaveBeenCalled()
    expect(toastMock.error).not.toHaveBeenCalled()
})

it("does not redirect or report the old logout after moving to the signup form", async () => {
    vi.spyOn(coordinator, "accountCoordinationEnabled").mockReturnValue(true)
    vi.spyOn(coordinator, "captureAccountIntent").mockReturnValue("origin")
    vi.spyOn(coordinator, "accountIntentIsCurrent").mockReturnValue(true)
    const pending = Promise.withResolvers<void>()
    const command = vi.spyOn(coordinator, "accountCommand").mockReturnValue(pending.promise)
    const { result } = mount()
    const previous = location.pathname

    try {
        history.replaceState(null, "", "/")
        act(() => result.current.logout())
        await waitFor(() => expect(command).toHaveBeenCalledTimes(1))
        history.replaceState(null, "", "/signup")
        await act(async () => pending.reject(new Error("Server revocation failed.")))
        await waitFor(() => expect(result.current.isLogoutLoading).toBe(false))

        expect(router.replace).not.toHaveBeenCalled()
        expect(router.refresh).not.toHaveBeenCalled()
        expect(toastMock.error).not.toHaveBeenCalled()
    } finally {
        history.replaceState(null, "", previous)
    }
})

it.each([false, true])("registers from malformed storage only if it is unchanged (replaced=%s)", async (replaced) => {
    vi.resetModules()
    const coordinator = await import("./account-coordination")
    const { useAuth } = await import("./use-auth")
    const digest = Promise.withResolvers<ArrayBuffer>()
    vi.stubGlobal("crypto", { ...webcrypto, subtle: { digest: () => digest.promise }, randomUUID: () => webcrypto.randomUUID() })
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() } })
    const dispose = coordinator.enableAccountCoordination()
    localStorage.setItem("chronoverse.account", "{")
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }))
        .mockResolvedValueOnce(Response.json({ ...user, email: credentials.email }))
    const client = new QueryClient()
    clients.push(client)
    const { result } = renderHook(useAuth, {
        wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
    })

    try {
        act(() => result.current.signup(credentials))
        if (replaced) localStorage.setItem("chronoverse.account", "[")
        await act(async () => digest.resolve(new Uint8Array([1, 2, 3]).buffer))
        if (replaced) {
            expect(fetchMock).not.toHaveBeenCalled()
            expect(localStorage.getItem("chronoverse.account")).toBe("[")
        } else {
            await waitFor(() => expect(router.push).toHaveBeenCalledWith("/"))
            expect(request()).toMatchObject({ url: apiEndpoints.auth.signup, method: "POST" })
            expect(coordinator.accountView().account?.user.email).toBe(credentials.email)
        }
        expect(toastMock.error).not.toHaveBeenCalled()
    } finally {
        dispose()
        localStorage.clear()
        sessionStorage.clear()
    }
})
