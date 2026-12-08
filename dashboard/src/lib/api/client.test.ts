import { describe, expect, it, vi } from "vitest"

import { createIdempotencyKey, fetchApi, fetchApiJson } from "./client"

const coordination = vi.hoisted(() => ({
    accountView: vi.fn(() => ({}) as { account?: Record<string, unknown> }),
    accountCsrf: vi.fn(),
    expireAccount: vi.fn(),
    requireAccount: vi.fn(),
}))
vi.mock("@/features/auth/account-coordination", () => coordination)

describe("createIdempotencyKey", () => {
    it("creates cryptographically secure UUID command identities", () => {
        expect(createIdempotencyKey()).toMatch(
            /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
        )
    })
})

describe("fetchApi", () => {
    it("echoes the csrf cookie as X-CSRF-Token", async () => {
        vi.stubGlobal("document", { cookie: "csrf=tok123" })
        const seen = new Headers()
        vi.stubGlobal(
            "fetch",
            vi.fn(async (_url: string, opts: RequestInit = {}) => {
                new Headers(opts.headers).forEach((v, k) => seen.set(k, v))
                return new Response("{}", { status: 200 })
            }),
        )
        try {
            await fetchApi("http://x/", "boom", { method: "POST" })
            expect(seen.get("X-CSRF-Token")).toBe("tok123")
        } finally {
            vi.unstubAllGlobals()
        }
    })

    it("expires the account when the protected csrf refresh is rejected", async () => {
        const account = { token: "account-token" }
        vi.stubGlobal("document", { cookie: "" })
        coordination.accountView.mockReturnValue({ account } as never)
        coordination.accountCsrf.mockRejectedValueOnce(Object.assign(new Error("unauthorized"), { status: 401 }))
        const request = vi.fn()
        vi.stubGlobal("fetch", request)
        try {
            await expect(fetchApi("/notifications", "mark-read failed", { method: "PUT" })).rejects.toMatchObject({ status: 401 })
            expect(coordination.accountCsrf).toHaveBeenCalledOnce()
            expect(coordination.expireAccount).toHaveBeenCalledExactlyOnceWith(account)
            expect(request).not.toHaveBeenCalled()
        } finally {
            coordination.accountView.mockReturnValue({})
            coordination.expireAccount.mockClear()
            vi.unstubAllGlobals()
        }
    })

    it("keeps the account when the csrf refresh fails for another reason", async () => {
        const account = { token: "account-token" }
        vi.stubGlobal("document", { cookie: "" })
        coordination.accountView.mockReturnValue({ account } as never)
        coordination.accountCsrf.mockRejectedValueOnce(Object.assign(new Error("unavailable"), { status: 503 }))
        const request = vi.fn()
        vi.stubGlobal("fetch", request)
        try {
            await expect(fetchApi("/notifications", "mark-read failed", { method: "PUT" })).rejects.toMatchObject({ status: 503 })
            expect(coordination.expireAccount).not.toHaveBeenCalled()
            expect(request).not.toHaveBeenCalled()
        } finally {
            coordination.accountView.mockReturnValue({})
            coordination.expireAccount.mockClear()
            vi.unstubAllGlobals()
        }
    })

    it("fetches the token over CORS when the cookie is unreadable", async () => {
        vi.stubEnv("NEXT_PUBLIC_API_URL", "https://api.example.com/edge")
        vi.resetModules()
        vi.stubGlobal("document", { cookie: "" })
        const calls: Array<{ url: string; headers: Headers; cache?: RequestCache }> = []
        vi.stubGlobal(
            "fetch",
            vi.fn(async (url: string, opts: RequestInit = {}) => {
                calls.push({ url, headers: new Headers(opts.headers), cache: opts.cache })
                if (url.endsWith("/auth/csrf")) {
                    return new Response(JSON.stringify({ csrfToken: "fresh" }), { status: 200 })
                }
                return new Response("{}", { status: 200 })
            }),
        )
        try {
            const { fetchApi: configuredFetchApi } = await import("./client")
            await configuredFetchApi("http://api.example.com/workflows", "boom", { method: "POST" })
            expect(calls[0].url).toBe("https://api.example.com/edge/auth/csrf")
            expect(calls[0].cache).toBe("no-store")
            expect(calls.at(-1)?.headers.get("X-CSRF-Token")).toBe("fresh")
        } finally {
            vi.unstubAllGlobals()
            vi.unstubAllEnvs()
            vi.resetModules()
        }
    })

    it.each(["before", "during"])("cancels a workflow write %s CSRF bootstrap", async (when) => {
        vi.stubGlobal("document", { cookie: "" })
        const bootstrap = Promise.withResolvers<Response>()
        const fetchRequest = vi.fn<typeof fetch>(() => bootstrap.promise)
        vi.stubGlobal("fetch", fetchRequest)
        const controller = new AbortController()
        const reason = new DOMException("Workflow session changed", "AbortError")

        try {
            if (when === "before") controller.abort(reason)
            const request = fetchApi("/workflows/w1", "delete failed", { method: "DELETE", signal: controller.signal })
            if (when === "during") controller.abort(reason)
            bootstrap.resolve(new Response(JSON.stringify({ csrfToken: "old-session-token" })))

            await expect(request).rejects.toBe(reason)
            if (when === "during") {
                expect(fetchRequest).toHaveBeenCalledExactlyOnceWith(expect.stringMatching(/\/auth\/csrf$/), expect.objectContaining({
                    signal: controller.signal,
                }))
            } else {
                expect(fetchRequest).not.toHaveBeenCalled()
            }
        } finally {
            vi.unstubAllGlobals()
        }
    })

    it("refetches per mutation instead of reusing a stale token", async () => {
        vi.stubGlobal("document", { cookie: "" })
        const csrfCalls: string[] = []
        const mutationTokens: Array<string | null> = []
        vi.stubGlobal(
            "fetch",
            vi.fn(async (url: string, opts: RequestInit = {}) => {
                if (url.endsWith("/auth/csrf")) {
                    csrfCalls.push(url)
                    return new Response(JSON.stringify({ csrfToken: `tok${csrfCalls.length}` }), {
                        status: 200,
                    })
                }
                mutationTokens.push(new Headers(opts.headers).get("X-CSRF-Token"))
                return new Response("{}", { status: 200 })
            }),
        )
        try {
            await fetchApi("http://api.example.com/workflows", "boom", { method: "POST" })
            await fetchApi("http://api.example.com/workflows", "boom", { method: "POST" })
            expect(csrfCalls).toHaveLength(2)
            expect(mutationTokens).toEqual(["tok1", "tok2"])
        } finally {
            vi.unstubAllGlobals()
        }
    })

    // Single argument: also covers the default message and default options.
    it("uses the default message when the error body is blank", async () => {
        vi.stubGlobal("fetch", vi.fn(async () => new Response("   ", { status: 500 })))
        try {
            await expect(fetchApi("http://x/")).rejects.toMatchObject({ message: "API request failed", status: 500 })
        } finally {
            vi.unstubAllGlobals()
        }
    })

    it("uses the given message when the error body cannot be read", async () => {
        vi.stubGlobal(
            "fetch",
            vi.fn(async () => ({ ok: false, text: () => Promise.reject(new Error("stream closed")) })),
        )
        try {
            await expect(fetchApi("http://x/", "boom")).rejects.toThrow(new Error("boom"))
        } finally {
            vi.unstubAllGlobals()
        }
    })

    it("keeps a caller-supplied Content-Type instead of defaulting it", async () => {
        const seen = new Headers()
        vi.stubGlobal(
            "fetch",
            vi.fn(async (_url: string, opts: RequestInit = {}) => {
                new Headers(opts.headers).forEach((v, k) => seen.set(k, v))
                return new Response("{}", { status: 200 })
            }),
        )
        try {
            await fetchApi("http://x/", "boom", { headers: { "Content-Type": "text/plain" } })
            expect(seen.get("Content-Type")).toBe("text/plain")
        } finally {
            vi.unstubAllGlobals()
        }
    })

    it.each(["GET", "HEAD"])("sends %s with no-store and without fetching a csrf token", async (method) => {
        vi.stubGlobal("document", { cookie: "" })
        const fetcher = vi.fn(async () => new Response(null, { status: 200 }))
        vi.stubGlobal("fetch", fetcher)
        try {
            await fetchApi("http://x/", "boom", { method, cache: "force-cache" })
            expect(fetcher).toHaveBeenCalledTimes(1)
            expect(fetcher).toHaveBeenCalledWith("http://x/", expect.objectContaining({ method, cache: "no-store" }))
        } finally {
            vi.unstubAllGlobals()
        }
    })

    it("still sends the request when there is no document to read a cookie from", async () => {
        vi.stubGlobal("document", undefined)
        const urls: string[] = []
        vi.stubGlobal(
            "fetch",
            vi.fn(async (url: string) => {
                urls.push(url)
                return new Response("{}", { status: 200 })
            }),
        )
        try {
            await fetchApi("http://x/", "boom", { method: "POST" })
            expect(urls).toEqual(["http://x/"])
        } finally {
            vi.unstubAllGlobals()
        }
    })

    // The non-OK body carries a token on purpose: the client must not take one
    // from a failed response, and a body that parses would mask that.
    it.each([
        ["is unreachable", () => Promise.reject(new TypeError("network down"))],
        ["answers non-OK", () => Promise.resolve(new Response(JSON.stringify({ csrfToken: "must-not-be-used" }), { status: 500 }))],
        ["answers without a token", () => Promise.resolve(new Response("{}", { status: 200 }))],
    ])("sends the request untokenized when the csrf endpoint %s", async (_case, csrfResponse) => {
        vi.stubGlobal("document", { cookie: "" })
        let token: string | null | undefined
        vi.stubGlobal(
            "fetch",
            vi.fn(async (url: string, opts: RequestInit = {}) => {
                if (url.endsWith("/auth/csrf")) {
                    return await csrfResponse()
                }
                token = new Headers(opts.headers).get("X-CSRF-Token")
                return new Response("{}", { status: 200 })
            }),
        )
        try {
            await fetchApi("http://x/", "boom", { method: "POST" })
            expect(token).toBeNull()
        } finally {
            vi.unstubAllGlobals()
        }
    })
})

describe("fetchApiJson", () => {
    // Single argument: also covers the default message and default options.
    it("returns the parsed body", async () => {
        vi.stubGlobal(
            "fetch",
            vi.fn(async () => new Response(JSON.stringify({ id: "w1", total: 2 }), { status: 200 })),
        )
        try {
            await expect(fetchApiJson("http://x/")).resolves.toEqual({ id: "w1", total: 2 })
        } finally {
            vi.unstubAllGlobals()
        }
    })

    // Delegates to fetchApi, so a failed request must reject with the same
    // message rather than surfacing a JSON parse failure.
    it("rejects with the fetchApi message instead of a parse error", async () => {
        vi.stubGlobal("fetch", vi.fn(async () => new Response("not json", { status: 500 })))
        try {
            await expect(fetchApiJson("http://x/", "boom")).rejects.toMatchObject({ message: "boom: not json", status: 500 })
        } finally {
            vi.unstubAllGlobals()
        }
    })

    it("sends csrf with the body request like any other mutation", async () => {
        vi.stubGlobal("document", { cookie: "csrf=tok123" })
        let token: string | null = null
        vi.stubGlobal(
            "fetch",
            vi.fn(async (_url: string, opts: RequestInit = {}) => {
                token = new Headers(opts.headers).get("X-CSRF-Token")
                return new Response("{}", { status: 200 })
            }),
        )
        try {
            await fetchApiJson("http://x/", "boom", { method: "POST" })
            expect(token).toBe("tok123")
        } finally {
            vi.unstubAllGlobals()
        }
    })
})

it("rechecks write authority after CSRF lookup before sending the request", async () => {
    vi.stubGlobal("document", { cookie: "" })
    const request = vi.fn(async () => new Response(JSON.stringify({ csrfToken: "token" })))
    vi.stubGlobal("fetch", request)
    const retired = new DOMException("Notification view retired", "AbortError")
    try {
        await expect(fetchApi("/notifications", "mark-read failed", {
            method: "PUT",
            beforeDispatch: () => { throw retired },
        })).rejects.toBe(retired)
        expect(request).toHaveBeenCalledExactlyOnceWith(expect.stringMatching(/\/auth\/csrf$/), expect.anything())
    } finally {
        vi.unstubAllGlobals()
    }
})
