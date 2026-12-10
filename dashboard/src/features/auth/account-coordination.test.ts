// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const accountKey = "chronoverse.account"

beforeEach(() => {
    vi.resetModules()
    localStorage.clear()
    sessionStorage.clear()
    vi.stubGlobal("isSecureContext", true)
    vi.stubGlobal("navigator", {
        locks: { request: async (_name: string, _options: unknown, run: () => unknown) => run() },
    })
})

afterEach(() => {
    vi.unstubAllGlobals()
})

it("keeps a cookie success closed when fresh User verification fails", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
        .mockResolvedValueOnce(new Response("session not available", { status: 401 }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    localStorage.setItem(accountKey, JSON.stringify({ token: "old", phase: "locked" }))
    sessionStorage.setItem("chronoverse.logout", "old")
    await expect(coordinator.accountCommand("login", coordinator.captureAccountIntent(), {
        email: "first@example.test",
        body: JSON.stringify({ email: "first@example.test", password: "fixture" }),
    }, () => true)).rejects.toThrow("the session could not be verified")
    expect(requests.mock.calls.map(([url]) => String(url).split("/").at(-1))).toEqual(["login", "users"])
    expect(coordinator.accountView()).toMatchObject({ state: "locked" })
    await coordinator.bootstrapAccount()
    expect(sessionStorage.getItem("chronoverse.logout")).toBe("old")
    expect(requests).toHaveBeenCalledTimes(2)
})

it("detects account replacement at effect entry before a storage event arrives", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({ email: "first@example.test" })))
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const old = coordinator.accountView().account!
    expect(old.user.email).toBe("first@example.test")

    localStorage.setItem(accountKey, JSON.stringify({ token: "replacement", phase: "bootstrap-eligible" }))
    const save = vi.fn()
    await expect(coordinator.saveForAccount(old, save)).rejects.toMatchObject({ name: "AbortError" })
    expect(save).not.toHaveBeenCalled()
    expect(old.signal.aborted).toBe(true)
    expect(coordinator.accountView()).toEqual({ state: "continue", promptToken: "replacement" })
})

it("locks an orphan cookie writer before any protected bootstrap request", async () => {
    const requests = vi.fn()
    vi.stubGlobal("fetch", requests)
    localStorage.setItem(accountKey, JSON.stringify({ token: "current", phase: "bootstrap-eligible", writer: true }))
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount(true)
    expect(requests).not.toHaveBeenCalled()
    expect(coordinator.accountView()).toEqual({ state: "locked" })
    expect(JSON.parse(localStorage.getItem(accountKey)!)).toEqual({ token: "current", phase: "locked" })
})

it("retains only the original CSRF token for an explicitly retried rejected logout", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "stale" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "original" }))
        .mockResolvedValueOnce(new Response("rejected", { status: 429 }))
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const session = coordinator.accountView().account!
    await coordinator.accountCsrf(session)
    await expect(coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)).rejects.toMatchObject({ status: 429 })
    expect(session.signal.aborted).toBe(true)
    expect(coordinator.accountView()).toMatchObject({ state: "locked", retryLogout: true })
    expect(Boolean(coordinator.accountView().retryLogout)).toBe(true)
    await coordinator.retryAccountLogout()
    expect(requests.mock.calls.map(([url]) => String(url).split("/").at(-1))).toEqual(["users", "csrf", "csrf", "logout", "logout"])
    for (const [, request] of requests.mock.calls.slice(3)) {
        expect(new Headers(request?.headers).get("X-CSRF-Token")).toBe("original")
    }
    expect(coordinator.accountView()).toEqual({ state: "signed-out" })
})


it("does not dispatch a queued duplicate sign-out retry after an ambiguous outcome", async () => {
    let lockTail = Promise.resolve<unknown>(undefined)
    vi.stubGlobal("navigator", {
        locks: { request: (_name: string, _options: unknown, run: () => unknown) => {
            const request = lockTail.then(run)
            lockTail = request.catch(() => undefined)
            return request
        } },
    })
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "original" }))
        .mockResolvedValueOnce(new Response("rejected", { status: 403 }))
        .mockRejectedValueOnce(new TypeError("Network error"))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    await expect(coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)).rejects.toMatchObject({ status: 403 })

    const [first, second] = await Promise.allSettled([coordinator.retryAccountLogout(), coordinator.retryAccountLogout()])
    expect(first).toMatchObject({ status: "rejected", reason: { name: "TypeError" } })
    expect(second).toMatchObject({ status: "rejected", reason: { name: "AbortError" } })
    expect(requests).toHaveBeenCalledTimes(4)
    expect(Boolean(coordinator.accountView().retryLogout)).toBe(false)
})

it("keeps the account open after a rate-limited CSRF refresh", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(new Response("rate limited", { status: 429 }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "fresh" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const account = coordinator.accountView().account!

    await expect(coordinator.accountCsrf(account)).rejects.toMatchObject({ status: 429 })
    expect(coordinator.accountView().account).toBe(account)
    expect(account.signal.aborted).toBe(false)
    expect(JSON.parse(localStorage.getItem(accountKey)!)).toEqual({ token: account.token, phase: "bootstrap-eligible" })
    await expect(coordinator.accountCsrf(account)).resolves.toBe("fresh")
})

it("retires the account when a protected CSRF refresh is rejected", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(new Response("expired", { status: 401 }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const account = coordinator.accountView().account!

    await expect(coordinator.accountCsrf(account)).rejects.toMatchObject({ status: 401 })
    expect(coordinator.accountView()).toEqual({ state: "signed-out" })
    expect(account.signal.aborted).toBe(true)
    expect(JSON.parse(localStorage.getItem(accountKey)!)).toMatchObject({ token: account.token, phase: "bootstrap-eligible" })
})

it("retires a restored document if the tab locally signed out under the same token", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({ email: "first@example.test" })))
    const coordinator = await import("./account-coordination")
    const deactivate = coordinator.enableAccountCoordination()
    try {
        await coordinator.bootstrapAccount()
        const account = coordinator.accountView().account!
        window.dispatchEvent(new PageTransitionEvent("pagehide"))
        sessionStorage.setItem("chronoverse.logout", account.token)
        window.dispatchEvent(new PageTransitionEvent("pageshow"))
        expect(account.signal.aborted).toBe(true)
        expect(coordinator.accountView()).toEqual({ state: "locked" })
        expect(document.documentElement.dataset.accountSuspended).toBe("true")
    } finally {
        deactivate()
    }
})

it("refreshes a protected write credential instead of reusing the expired token", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "old" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "next" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const account = coordinator.accountView().account!

    await expect(coordinator.accountCsrf(account)).resolves.toBe("old")
    await expect(coordinator.accountCsrf(account)).resolves.toBe("next")
    expect(requests.mock.calls.map(([url]) => String(url).split("/").at(-1))).toEqual(["users", "csrf", "csrf"])
})

it("locks recovery when a CSRF response cannot be verified", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json(null))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const account = coordinator.accountView().account!

    await expect(coordinator.accountCsrf(account)).rejects.toThrow("CSRF token could not be verified.")
    expect(account.signal.aborted).toBe(true)
    expect(JSON.parse(localStorage.getItem(accountKey)!)).toEqual({ token: account.token, phase: "locked" })
})

it("allows a peer to continue only after explicitly verifying the replacement account", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ email: "second@example.test" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const old = coordinator.accountView().account!
    await coordinator.bootstrapAccount()
    expect(requests).toHaveBeenCalledTimes(1)

    localStorage.setItem(accountKey, JSON.stringify({ token: "replacement", phase: "bootstrap-eligible" }))
    await coordinator.bootstrapAccount()
    expect(coordinator.accountView()).toEqual({ state: "continue", promptToken: "replacement" })
    expect(old.signal.aborted).toBe(true)
    await coordinator.bootstrapAccount(true)
    expect(coordinator.accountView().account?.user.email).toBe("second@example.test")

    localStorage.removeItem(accountKey)
    await coordinator.bootstrapAccount()
    expect(coordinator.accountView()).toEqual({ state: "locked" })
    expect(requests).toHaveBeenCalledTimes(2)
})

it("declines an obsolete queued login before sending credentials", async () => {
    const requests = vi.fn()
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")

    await expect(coordinator.accountCommand("login", undefined, {}, () => false)).rejects.toMatchObject({ name: "AbortError" })
    expect(requests).not.toHaveBeenCalled()
    expect(localStorage.getItem(accountKey)).toBeNull()
})

it("clears a local recovery marker after logout succeeds", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "fresh" }))
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    await coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)

    expect(sessionStorage.getItem("chronoverse.logout")).toBeNull()
    expect(coordinator.accountView()).toEqual({ state: "signed-out" })
    expect(requests).toHaveBeenCalledTimes(3)
})

it("keeps recovery locked after an ambiguous initial logout", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "fresh" }))
        .mockRejectedValueOnce(new TypeError("Connection interrupted"))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()

    await expect(coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)).rejects.toThrow("Connection interrupted")
    expect(coordinator.accountView()).toEqual({ state: "locked" })
    await coordinator.bootstrapAccount(true)
    expect(coordinator.accountView()).toEqual({ state: "locked" })
    expect(Boolean(coordinator.accountView().retryLogout)).toBe(false)
    expect(requests).toHaveBeenCalledTimes(3)
})

it("clears an old local logout only when the replacement account is verified", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
        .mockResolvedValueOnce(Response.json({ email: "second@example.test" }))
    vi.stubGlobal("fetch", requests)
    localStorage.setItem(accountKey, JSON.stringify({ token: "old", phase: "locked" }))
    sessionStorage.setItem("chronoverse.logout", "old")
    const coordinator = await import("./account-coordination")

    await coordinator.accountCommand("login", "old", { email: "SECOND@example.test" }, () => true)

    expect(sessionStorage.getItem("chronoverse.logout")).toBeNull()
    expect(coordinator.accountView().account?.user.email).toBe("second@example.test")
    expect(requests).toHaveBeenCalledTimes(2)
})

it("uses the coordinated token and account cancellation on a signalless protected request", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "fresh" }))
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    const { fetchApi } = await import("@/lib/api/client")
    await coordinator.bootstrapAccount()
    const account = coordinator.accountView().account!

    await fetchApi("/users", "update failed", { method: "PUT" })

    expect(requests.mock.calls[2]?.[1]?.signal).toBe(account.signal)
    expect(new Headers(requests.mock.calls[2][1]?.headers).get("X-CSRF-Token")).toBe("fresh")
})

it("requires a new Continue when the prompted token changes while waiting for the lock", async () => {
    const blocker = Promise.withResolvers<void>()
    const calls = vi.fn<typeof fetch>().mockImplementation(async () => Response.json({ email: "first@example.test" }))
    vi.stubGlobal("fetch", calls)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    localStorage.setItem(accountKey, JSON.stringify({ token: "replacement", phase: "bootstrap-eligible" }))
    await coordinator.bootstrapAccount()
    const shown = coordinator.accountView().promptToken
    expect(shown).toBe("replacement")
    vi.stubGlobal("navigator", {
        locks: { request: async (_name: string, _options: unknown, run: () => unknown) => {
            await blocker.promise
            return run()
        } },
    })
    const continuing = coordinator.bootstrapAccount(true, shown)
    localStorage.setItem(accountKey, JSON.stringify({ token: "newer", phase: "bootstrap-eligible" }))
    blocker.resolve()
    await continuing

    expect(calls).toHaveBeenCalledTimes(1)
    expect(coordinator.accountView()).toEqual({ state: "continue", promptToken: "newer" })
    await coordinator.bootstrapAccount(true, "newer")
    expect(calls).toHaveBeenCalledTimes(2)
    expect(coordinator.accountView().account?.token).toBe("newer")
})

it("keeps a locally closed account locked even if the logout marker cannot be persisted", async () => {
    const calls = vi.fn<typeof fetch>().mockResolvedValue(Response.json({ email: "first@example.test" }))
    vi.stubGlobal("fetch", calls)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const setItem = vi.spyOn(Storage.prototype, "setItem").mockImplementationOnce(() => {
        throw new DOMException("Storage full", "QuotaExceededError")
    })
    try {
        await expect(coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)).rejects.toMatchObject({ name: "QuotaExceededError" })
        expect(sessionStorage.getItem("chronoverse.logout")).toBeNull()
        await coordinator.bootstrapAccount()
        expect(calls).toHaveBeenCalledTimes(1)
        expect(coordinator.accountView()).toEqual({ state: "locked" })
    } finally {
        setItem.mockRestore()
    }
})

it("closes an established account when shared storage disappears or becomes unreadable", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({ email: "first@example.test" })))
    const coordinator = await import("./account-coordination")
    const deactivate = coordinator.enableAccountCoordination()
    try {
        await coordinator.bootstrapAccount()
        const account = coordinator.accountView().account!
        localStorage.removeItem(accountKey)
        window.dispatchEvent(new StorageEvent("storage", { key: "unrelated" }))
        expect(account.signal.aborted).toBe(false)
        window.dispatchEvent(new StorageEvent("storage", { key: accountKey }))
        expect(account.signal.aborted).toBe(true)
        expect(coordinator.accountView()).toEqual({ state: "locked" })

        localStorage.setItem(accountKey, JSON.stringify({ phase: "invalid" }))
        window.dispatchEvent(new StorageEvent("storage", { key: accountKey }))
        expect(coordinator.accountView()).toEqual({ state: "unavailable" })
    } finally {
        deactivate()
    }
})

it("does not reopen the previous account after a successful sign-in without the expected cookie", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()

    await expect(coordinator.accountCommand("login", coordinator.captureAccountIntent(), { email: "second@example.test" }, () => true))
        .rejects.toThrow("the session could not be verified")
    expect(coordinator.accountView()).toEqual({ state: "locked" })
    expect(JSON.parse(localStorage.getItem(accountKey)!).phase).toBe("locked")
    await coordinator.bootstrapAccount(true)
    expect(requests).toHaveBeenCalledTimes(3)
})

it("closes an unauthenticated bootstrap without offering Continue", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("expired", { status: 401 })))
    const coordinator = await import("./account-coordination")

    await coordinator.bootstrapAccount()

    expect(coordinator.accountView()).toEqual({ state: "signed-out" })
})

it("retires an open account whose session a protected request rejected", async () => {
    const requests = vi.fn<typeof fetch>().mockResolvedValue(Response.json({ email: "first@example.test" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const account = coordinator.accountView().account!

    coordinator.expireAccount(account)

    expect(coordinator.accountView()).toEqual({ state: "signed-out" })
    expect(account.signal.aborted).toBe(true)
    expect(coordinator.accountIsCurrent(account)).toBe(false)
    expect(requests).toHaveBeenCalledTimes(1)
})

it("cancels the protected bootstrap request when its route exits", async () => {
    const requests = vi.fn<typeof fetch>().mockImplementation(async (_url, init) => {
        const signal = init?.signal
        return new Promise((_resolve, reject) => {
            signal?.addEventListener("abort", () => reject(signal.reason), { once: true })
        })
    })
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    const mount = new AbortController()
    const ready = coordinator.bootstrapAccount(false, undefined, mount.signal)
    expect(requests).toHaveBeenCalledTimes(1)

    mount.abort()
    await ready

    expect(requests.mock.calls[0][1]?.signal?.aborted).toBe(true)
    expect(coordinator.accountView().account).toBeUndefined()
})

it("does not resurrect a discarded shared record after a CSRF response arrives", async () => {
    const csrf = Promise.withResolvers<Response>()
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockReturnValueOnce(csrf.promise)
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const account = coordinator.accountView().account!
    const pending = coordinator.accountCsrf(account)
    const outcome = expect(pending).rejects.toMatchObject({ name: "AbortError" })
    expect(requests).toHaveBeenCalledTimes(2)
    localStorage.removeItem(accountKey)

    csrf.resolve(Response.json({ csrfToken: "late" }))
    await outcome

    expect(localStorage.getItem(accountKey)).toBeNull()
    expect(account.signal.aborted).toBe(true)
    expect(coordinator.accountView()).toEqual({ state: "locked" })
})

it("requires Continue after an already-dispatched sign-in loses its initiating form", async () => {
    let lockTail = Promise.resolve<unknown>(undefined)
    vi.stubGlobal("navigator", {
        locks: { request: (_name: string, _options: unknown, run: () => unknown) => {
            const request = lockTail.then(run)
            lockTail = request.catch(() => undefined)
            return request
        } },
    })
    const login = Promise.withResolvers<Response>()
    const requests = vi.fn<typeof fetch>()
        .mockReturnValueOnce(login.promise)
        .mockResolvedValueOnce(Response.json({ email: "second@example.test" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    let formMounted = true
    const signingIn = coordinator.accountCommand("login", undefined, { email: "second@example.test" }, () => formMounted)
    await Promise.resolve()
    expect(requests).toHaveBeenCalledTimes(1)
    formMounted = false
    const entering = coordinator.bootstrapAccount()
    login.resolve(new Response(null, { status: 204 }))
    await Promise.all([signingIn, entering])

    expect(requests).toHaveBeenCalledTimes(2)
    expect(coordinator.accountView()).toMatchObject({ state: "continue", promptToken: expect.any(String) })
    expect(coordinator.accountView().account).toBeUndefined()
})

it("keeps an abandoned successful sign-in pending confirmation on a later mount", async () => {
    const login = Promise.withResolvers<Response>()
    const requests = vi.fn<typeof fetch>()
        .mockReturnValueOnce(login.promise)
        .mockResolvedValueOnce(Response.json({ email: "second@example.test" }))
        .mockResolvedValueOnce(Response.json({ email: "second@example.test" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    let formMounted = true
    const signingIn = coordinator.accountCommand("login", undefined, { email: "second@example.test" }, () => formMounted)
    formMounted = false
    login.resolve(new Response(null, { status: 204 }))
    await signingIn
    vi.resetModules()
    const reloaded = await import("./account-coordination")
    await reloaded.bootstrapAccount()

    expect(requests).toHaveBeenCalledTimes(2)
    expect(reloaded.accountView().account).toBeUndefined()
    const token = reloaded.accountView().promptToken
    expect(token).toEqual(expect.any(String))
    await reloaded.bootstrapAccount(true, token)
    expect(reloaded.accountView().account?.user.email).toBe("second@example.test")
    expect(requests).toHaveBeenCalledTimes(3)
})

it("does not send logout after the shared record disappears between its cookie writers", async () => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "fresh" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const write = Storage.prototype.setItem
    let csrfStarted = false
    const storage = vi.spyOn(Storage.prototype, "setItem").mockImplementation(function (this: Storage, key, value) {
        if (key === accountKey) {
            const next = JSON.parse(value)
            if (next.phase === "pending" && next.writer) csrfStarted = true
            if (next.phase === "pending" && !next.writer && csrfStarted) {
                queueMicrotask(() => localStorage.removeItem(accountKey))
            }
        }
        write.call(this, key, value)
    })
    try {
        await expect(coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true))
            .rejects.toMatchObject({ name: "AbortError" })
        expect(requests.mock.calls.map(([url]) => String(url).split("/").at(-1))).toEqual(["users", "csrf"])
        expect(localStorage.getItem(accountKey)).toBeNull()
        expect(coordinator.accountView()).toEqual({ state: "locked" })
    } finally {
        storage.mockRestore()
    }
})

it("requires a cold peer that saw pending sign-in to continue explicitly after reload", async () => {
    const blocker = Promise.withResolvers<void>()
    vi.stubGlobal("navigator", {
        locks: { request: async (_name: string, _options: unknown, run: () => unknown) => {
            await blocker.promise
            return run()
        } },
    })
    const requests = vi.fn<typeof fetch>().mockResolvedValue(Response.json({ email: "peer@example.test" }))
    vi.stubGlobal("fetch", requests)
    localStorage.setItem(accountKey, JSON.stringify({ token: "peer", phase: "pending" }))
    const coordinator = await import("./account-coordination")
    const firstMount = coordinator.bootstrapAccount()
    localStorage.setItem(accountKey, JSON.stringify({ token: "peer", phase: "bootstrap-eligible" }))
    blocker.resolve()
    await firstMount
    expect(coordinator.accountView()).toEqual({ state: "continue", promptToken: "peer" })
    expect(requests).not.toHaveBeenCalled()

    vi.resetModules()
    const reloaded = await import("./account-coordination")
    await reloaded.bootstrapAccount()
    expect(reloaded.accountView()).toEqual({ state: "continue", promptToken: "peer" })
    expect(requests).not.toHaveBeenCalled()
    await reloaded.bootstrapAccount(true, "peer")
    expect(reloaded.accountView().account?.user.email).toBe("peer@example.test")
})

it.each([false, true])("preserves a cleared record after the final logout response (retry=%s)", async (retry) => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "fresh" }))
    if (retry) requests.mockResolvedValueOnce(new Response(null, { status: 403 }))
    requests.mockResolvedValueOnce(new Response(null, { status: 204 }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const logout = () => coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)
    if (retry) await expect(logout()).rejects.toMatchObject({ status: 403 })
    const finalPost = retry ? 4 : 3
    const write = Storage.prototype.setItem
    const storage = vi.spyOn(Storage.prototype, "setItem").mockImplementation(function (this: Storage, key, value) {
        if (key === accountKey && requests.mock.calls.length === finalPost) {
            const next = JSON.parse(value)
            if (next.phase === "pending" && !next.writer) queueMicrotask(() => localStorage.removeItem(accountKey))
        }
        write.call(this, key, value)
    })
    try {
        await expect(retry ? coordinator.retryAccountLogout() : logout()).rejects.toMatchObject({ name: "AbortError" })
        expect(requests).toHaveBeenCalledTimes(finalPost)
        expect(localStorage.getItem(accountKey)).toBeNull()
        expect(sessionStorage.getItem("chronoverse.logout")).toBeTruthy()
        expect(Boolean(coordinator.accountView().retryLogout)).toBe(false)
        expect(coordinator.accountView()).toEqual({ state: "locked" })
    } finally {
        storage.mockRestore()
    }
})

it("publishes the removal of sign-out retry even when the tab stays locked", async () => {
    vi.stubGlobal("fetch", vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "fresh" }))
        .mockResolvedValueOnce(new Response(null, { status: 403 })))
    const coordinator = await import("./account-coordination")
    const deactivate = coordinator.enableAccountCoordination()
    try {
        await coordinator.bootstrapAccount()
        await expect(coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)).rejects.toMatchObject({ status: 403 })
        expect(coordinator.accountView()).toMatchObject({ state: "locked", retryLogout: true })
        const subscriber = vi.fn()
        const unsubscribe = coordinator.subscribeAccount(subscriber)
        localStorage.removeItem(accountKey)
        window.dispatchEvent(new StorageEvent("storage", { key: accountKey }))
        expect(subscriber).toHaveBeenCalledOnce()
        expect(coordinator.accountView()).toEqual({ state: "locked" })
        expect(sessionStorage.getItem("chronoverse.logout")).toBeTruthy()
        unsubscribe()
    } finally {
        deactivate()
    }
})

it.each([403, 429, 500])("reports retry eligibility after retry returns %i", async (status) => {
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "fresh" }))
        .mockResolvedValueOnce(new Response(null, { status: 403 }))
        .mockResolvedValueOnce(new Response(null, { status }))
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await expect(coordinator.retryAccountLogout()).rejects.toMatchObject({ name: "AbortError" })
    await coordinator.bootstrapAccount()
    await expect(coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)).rejects.toMatchObject({ status: 403 })
    await expect(coordinator.retryAccountLogout()).rejects.toMatchObject({ status })
    expect(Boolean(coordinator.accountView().retryLogout)).toBe(status !== 500)
    if (status !== 500) {
        await coordinator.retryAccountLogout()
        expect(coordinator.accountView()).toEqual({ state: "signed-out" })
        expect(new Headers(requests.mock.calls.at(-1)?.[1]?.headers).get("X-CSRF-Token")).toBe("fresh")
    }
})

it("requires Web Locks before verifying an account", async () => {
    vi.stubGlobal("navigator", {})
    const fetch = vi.fn()
    vi.stubGlobal("fetch", fetch)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    expect(fetch).not.toHaveBeenCalled()
    expect(coordinator.accountView().state).toBe("unavailable")
})

it("requires fresh confirmation after resuming a hidden tab with a pending peer change", async () => {
    const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false)
    const requests = vi.fn(async () => Response.json({ email: "first@example.test" }))
    vi.stubGlobal("fetch", requests)
    delete document.documentElement.dataset.accountSuspended
    const coordinator = await import("./account-coordination")
    const dispose = coordinator.enableAccountCoordination()
    const visibility = () => document.dispatchEvent(new Event("visibilitychange"))
    const storage = () => window.dispatchEvent(new StorageEvent("storage", { key: accountKey }))
    try {
        storage()
        localStorage.setItem(accountKey, JSON.stringify({ token: "existing", phase: "bootstrap-eligible" }))
        storage()
        expect(coordinator.accountView().state).toBe("checking")
        expect(requests).not.toHaveBeenCalled()
        hidden.mockReturnValue(true)
        await coordinator.bootstrapAccount()
        hidden.mockReturnValue(false)
        visibility()
        expect(document.documentElement.dataset.accountSuspended).toBeUndefined()
        hidden.mockReturnValue(true)
        visibility()
        expect(document.documentElement.dataset.accountSuspended).toBe("true")
        hidden.mockReturnValue(false)
        visibility()
        expect(document.documentElement.dataset.accountSuspended).toBeUndefined()
        hidden.mockReturnValue(true)
        visibility()
        localStorage.setItem(accountKey, JSON.stringify({ token: "replacement", phase: "pending" }))
        hidden.mockReturnValue(false)
        visibility()
        expect(document.documentElement.dataset.accountSuspended).toBe("true")
        expect(coordinator.accountView().account).toBeUndefined()
        expect(coordinator.accountView().state).toBe("checking")
        localStorage.setItem(accountKey, JSON.stringify({ token: "replacement", phase: "signed-out" }))
        storage()
        expect(coordinator.accountView().state).toBe("signed-out")
        localStorage.setItem(accountKey, JSON.stringify({ token: "replacement", phase: "bootstrap-eligible" }))
        visibility()
        expect(coordinator.accountView()).toMatchObject({ state: "continue", promptToken: "replacement" })
        expect(requests).toHaveBeenCalledTimes(1)
    } finally {
        dispose()
        hidden.mockRestore()
        delete document.documentElement.dataset.accountSuspended
    }
})

it("does not adopt an invalid User response or one for a retired token", async () => {
    const response = Promise.withResolvers<Response>()
    vi.stubGlobal("fetch", vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: 123 }))
        .mockReturnValueOnce(response.promise))
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    expect(coordinator.accountView().state).toBe("unavailable")
    const pending = coordinator.bootstrapAccount()
    localStorage.removeItem(accountKey)
    response.resolve(Response.json({ email: "stale@example.test" }))
    await pending
    expect(coordinator.accountView().account).toBeUndefined()
})

it("rejects logout submitted for a different token", async () => {
    const fetch = vi.fn(async () => Response.json({ email: "first@example.test" }))
    vi.stubGlobal("fetch", fetch)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    await expect(coordinator.accountCommand("logout", "stale", {}, () => true)).rejects.toMatchObject({ name: "AbortError" })
    expect(fetch).toHaveBeenCalledTimes(1)
    expect(coordinator.accountView().account?.user.email).toBe("first@example.test")
})

it.each(["lock", "response"])("rejects a late %s even before the timeout callback runs", async (stage) => {
    const now = vi.spyOn(performance, "now").mockReturnValue(0)
    const fetch = vi.fn(async () => {
        now.mockReturnValue(10_001)
        return Response.json({ email: "first@example.test" })
    })
    vi.stubGlobal("fetch", fetch)
    if (stage === "lock") {
        vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => {
            now.mockReturnValue(10_001)
            return run()
        } } })
    }
    try {
        const coordinator = await import("./account-coordination")
        await coordinator.bootstrapAccount()
        expect(coordinator.accountView().state).toBe("unavailable")
        expect(fetch).toHaveBeenCalledTimes(stage === "lock" ? 0 : 1)
    } finally {
        now.mockRestore()
    }
})

it("does not send queued logout after the same token becomes locked", async () => {
    const fetch = vi.fn(async () => Response.json({ email: "first@example.test" }))
    vi.stubGlobal("fetch", fetch)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const expected = coordinator.captureAccountIntent()
    const grant = Promise.withResolvers<void>()
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => {
        await grant.promise
        return run()
    } } })
    const logout = coordinator.accountCommand("logout", expected, {}, () => true)
    localStorage.setItem(accountKey, JSON.stringify({ token: expected, phase: "locked" }))
    grant.resolve()
    await expect(logout).rejects.toMatchObject({ name: "AbortError" })
    expect(fetch).toHaveBeenCalledTimes(1)
    expect(coordinator.accountView().state).toBe("locked")
})

it("preserves Continue across reload when a cold tab misses the pending phase", async () => {
    localStorage.setItem(accountKey, JSON.stringify({ token: "before", phase: "bootstrap-eligible" }))
    const fetch = vi.fn(async () => Response.json({ email: "replacement@example.test" }))
    vi.stubGlobal("fetch", fetch)
    vi.stubGlobal("navigator", { locks: { request: async (_name: string, _options: unknown, run: () => unknown) => {
        localStorage.setItem(accountKey, JSON.stringify({ token: "after", phase: "bootstrap-eligible" }))
        return run()
    } } })
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    vi.resetModules()
    const reloaded = await import("./account-coordination")
    await reloaded.bootstrapAccount()
    expect(reloaded.accountView()).toMatchObject({ state: "continue", promptToken: "after" })
    expect(fetch).not.toHaveBeenCalled()

    history.replaceState(null, "", "/?cursor=old&query=keep")
    try {
        const read = vi.fn(async () => Response.json({ email: "replacement@example.test" }))
        vi.stubGlobal("fetch", read)
        await reloaded.bootstrapAccount(true, "after")
        expect(reloaded.accountView().account?.user.email).toBe("replacement@example.test")
        expect(location.search).toBe("?query=keep")
    } finally {
        history.replaceState(null, "", "/")
    }
})

it("keeps Sign in after resume and persists Continue for a subsequent replacement", async () => {
    localStorage.setItem(accountKey, JSON.stringify({ token: "expired", phase: "bootstrap-eligible" }))
    const fetch = vi.fn(async () => new Response(null, { status: 401 }))
    vi.stubGlobal("fetch", fetch)
    const coordinator = await import("./account-coordination")
    const dispose = coordinator.enableAccountCoordination()
    try {
        await coordinator.bootstrapAccount()
        window.dispatchEvent(new Event("pageshow"))
        expect(coordinator.accountView()).toEqual({ state: "signed-out" })
        localStorage.setItem(accountKey, JSON.stringify({ token: "replacement", phase: "bootstrap-eligible" }))
        window.dispatchEvent(new Event("pageshow"))
        expect(coordinator.accountView()).toMatchObject({ state: "continue", promptToken: "replacement" })
        vi.resetModules()
        const reloaded = await import("./account-coordination")
        await reloaded.bootstrapAccount()
        expect(reloaded.accountView()).toMatchObject({ state: "continue", promptToken: "replacement" })
        expect(fetch).toHaveBeenCalledTimes(1)
    } finally { dispose() }
})

it("restores the prior cookie scope after a definite sign-in rejection", async () => {
    const fetch = vi.fn<typeof globalThis.fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(new Response(null, { status: 401 }))
    vi.stubGlobal("fetch", fetch)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const original = coordinator.captureAccountIntent()
    await expect(coordinator.accountCommand("login", original, {}, () => true)).rejects.toMatchObject({ status: 401 })
    expect(JSON.parse(localStorage.getItem(accountKey)!)).toEqual({ token: original, phase: "bootstrap-eligible" })
    expect(coordinator.accountView()).toMatchObject({ state: "continue", promptToken: original })
    expect(coordinator.accountView().account).toBeUndefined()
})

it("allows deliberate sign-in to recover malformed coordination storage", async () => {
    localStorage.setItem(accountKey, "{")
    const fetch = vi.fn<typeof globalThis.fetch>()
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
    vi.stubGlobal("fetch", fetch)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    expect(coordinator.accountView().state).toBe("unavailable")
    expect(fetch).not.toHaveBeenCalled()
    await coordinator.accountCommand("login", coordinator.captureAccountIntent(), { email: "first@example.test" }, () => true)
    expect(coordinator.accountView().account?.user.email).toBe("first@example.test")
})

it("leaves a first-time visitor signed out after rejected sign-in", async () => {
    const fetch = vi.fn<typeof globalThis.fetch>().mockResolvedValueOnce(new Response(null, { status: 401 }))
    vi.stubGlobal("fetch", fetch)
    const coordinator = await import("./account-coordination")
    await expect(coordinator.accountCommand("login", undefined, {}, () => true)).rejects.toMatchObject({ status: 401 })
    await coordinator.bootstrapAccount()
    expect(coordinator.accountView().state).toBe("signed-out")
    expect(fetch).toHaveBeenCalledTimes(1)
})

it.each(["login", "signup"] as const)("retires a queued %s when a sign-out retry wins the lock", async (kind) => {
    let lockTail = Promise.resolve<unknown>(undefined)
    const locks = {
        request: (_name: string, _options: unknown, run: () => unknown) => {
            const request = lockTail.then(run)
            lockTail = request.catch(() => undefined)
            return request
        },
    }
    vi.stubGlobal("navigator", { locks })
    const requests = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
        .mockResolvedValueOnce(Response.json({ csrfToken: "original" }))
        .mockResolvedValueOnce(new Response(null, { status: 403 }))
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
        .mockResolvedValueOnce(Response.json({ email: "replacement@example.test" }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    await expect(coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)).rejects.toMatchObject({ status: 403 })

    const release = Promise.withResolvers<void>()
    void locks.request(accountKey, {}, () => release.promise)
    const retry = coordinator.retryAccountLogout()
    const signIn = coordinator.accountCommand(kind, coordinator.captureAccountIntent(), { email: "replacement@example.test" }, () => true)
    release.resolve()
    const [logout, replacement] = await Promise.allSettled([retry, signIn])

    expect(logout.status).toBe("fulfilled")
    expect(replacement).toMatchObject({ status: "rejected", reason: { name: "AbortError" } })
    expect(requests).toHaveBeenCalledTimes(4)
    expect(coordinator.accountView()).toEqual({ state: "signed-out" })
})

it.each([
    [429, true, true, 204],
    [429, true, true, 403],
    [429, true, true, 429],
    [429, false, false, 204],
    [401, true, false, 204],
    [500, true, false, 204],
])("handles sign-out retry after refresh returns %i (cached=%s, eligible=%s, retry status=%i)", async (status, cached, canRetry, retryStatus) => {
    const requests = vi.fn<typeof fetch>().mockResolvedValueOnce(Response.json({ email: "first@example.test" }))
    if (cached) requests.mockResolvedValueOnce(Response.json({ csrfToken: "original" }))
    requests.mockResolvedValueOnce(new Response(null, { status }))
        .mockResolvedValueOnce(new Response(null, { status: retryStatus }))
        .mockResolvedValueOnce(new Response(null, { status: 204 }))
    vi.stubGlobal("fetch", requests)
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    if (cached) await coordinator.accountCsrf(coordinator.accountView().account!)
    await expect(coordinator.accountCommand("logout", coordinator.captureAccountIntent(), {}, () => true)).rejects.toMatchObject({ status })
    expect(requests.mock.calls.some(([url]) => String(url).endsWith("/auth/logout"))).toBe(false)
    expect(coordinator.accountView().state).toBe("locked")
    expect(Boolean(coordinator.accountView().retryLogout)).toBe(canRetry)
    if (canRetry) {
        if (retryStatus === 204) await coordinator.retryAccountLogout()
        else await expect(coordinator.retryAccountLogout()).rejects.toMatchObject({ status: retryStatus })
        const [url, request] = requests.mock.calls.at(-1)!
        expect(String(url)).toMatch(/\/auth\/logout$/)
        expect(new Headers(request?.headers).get("X-CSRF-Token")).toBe("original")
        if (retryStatus === 403) {
            expect(coordinator.accountView()).toEqual({ state: "locked" })
            await expect(coordinator.retryAccountLogout()).rejects.toMatchObject({ name: "AbortError" })
        } else {
            if (retryStatus === 429) await coordinator.retryAccountLogout()
            expect(coordinator.accountView()).toEqual({ state: "signed-out" })
        }
    }
})

it("exposes the checking view as the initial snapshot", async () => {
    const coordinator = await import("./account-coordination")
    expect(coordinator.initialAccountView()).toEqual({ state: "checking" })
})

it("gives up when the account lock never releases", async () => {
    vi.useFakeTimers()
    try {
        vi.stubGlobal("navigator", {
            locks: {
                request: (_name: string, options: { signal: AbortSignal }) => new Promise((_resolve, reject) => {
                    options.signal.addEventListener("abort", () => reject(options.signal.reason))
                }),
            },
        })
        const coordinator = await import("./account-coordination")
        const pending = coordinator.bootstrapAccount()
        await vi.advanceTimersByTimeAsync(10_000)
        await pending
        expect(coordinator.accountView()).toMatchObject({ state: "unavailable" })
    } finally {
        vi.useRealTimers()
    }
})

it("gives up on verification when the session request never settles", async () => {
    vi.useFakeTimers()
    try {
        vi.stubGlobal("fetch", vi.fn((_url: string, init: RequestInit) => new Promise<Response>((_resolve, reject) => {
            init.signal?.addEventListener("abort", () => reject(init.signal?.reason))
        })))
        const coordinator = await import("./account-coordination")
        const pending = coordinator.bootstrapAccount()
        await vi.advanceTimersByTimeAsync(10_000)
        await pending
        expect(coordinator.accountView()).toMatchObject({ state: "unavailable" })
    } finally {
        vi.useRealTimers()
    }
})

it("treats an unreadable intent as stale instead of throwing", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({ email: "first@example.test" })))
    const coordinator = await import("./account-coordination")
    await coordinator.bootstrapAccount()
    const secure = vi.spyOn(window, "isSecureContext", "get").mockReturnValue(false)
    try {
        expect(coordinator.accountIntentIsCurrent("token")).toBe(false)
    } finally {
        secure.mockRestore()
    }
})
