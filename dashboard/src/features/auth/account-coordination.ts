"use client"

import { apiEndpoints } from "@/lib/api/endpoints"
import type { User } from "@/features/users/types"

type Phase = "bootstrap-eligible" | "pending" | "signed-out" | "locked"
// A writer marker outlives the tab that dispatched a cookie-changing request.
type AccountRecord = { token: string; phase: Phase; writer?: true }
type Account = { token: string; user: User; signal: AbortSignal; workflowCursorReset: boolean }
type View = { account?: Account; promptToken?: string; retryLogout?: boolean; state: "checking" | "continue" | "signed-out" | "locked" | "unavailable" }

const key = "chronoverse.account"
const logoutKey = "chronoverse.logout"
const seenKey = "chronoverse.account.seen"
const continueKey = "chronoverse.account.continue"
const workflowCursorResetKey = "chronoverse.account.workflow-cursor-reset"
const budget = 10_000
const initial: View = { state: "checking" }
let view = initial
let enabled = false
let controller: AbortController | undefined
let csrf = ""
let logoutRetry: { token: string; csrf: string; unrefreshed?: boolean } | undefined
let seen: string | undefined
let localSignOut: string | undefined
let rejectedSession: string | undefined
const listeners = new Set<() => void>()

const expired = () => new DOMException("Account operation timed out. Try again.", "TimeoutError")
const retired = () => new DOMException("The dashboard account changed.", "AbortError")

function readRecord(value = localStorage.getItem(key)): AccountRecord | undefined {
    if (!value) return
    const record = JSON.parse(value) as AccountRecord
    if (typeof record?.token !== "string" ||
        !["bootstrap-eligible", "pending", "signed-out", "locked"].includes(record.phase)) {
        throw new Error("Dashboard account storage is invalid.")
    }
    return record
}

function publish(next: View) {
    view = next
    listeners.forEach((listener) => listener())
}

function close(state: View["state"], promptToken?: string) {
    if (view.account) document.documentElement.dataset.accountSuspended = "true"
    controller?.abort(retired())
    controller = undefined
    csrf = ""
    const retryLogout = state === "locked" && logoutRetry ? true : undefined
    if (view.account || view.state !== state || view.promptToken !== promptToken || view.retryLogout !== retryLogout) {
        publish({ state, promptToken, retryLogout })
    }
}

function promptContinue(token: string) {
    sessionStorage.setItem(continueKey, token)
    close("continue", token)
}

function writeRecord(record: AccountRecord) {
    localStorage.setItem(key, JSON.stringify(record))
    remember(record.token)
}

function remember(token: string) {
    sessionStorage.setItem(seenKey, token)
    seen = token
}

function newRecord<P extends Phase>(phase: P): { token: string; phase: P } {
    return { token: crypto.randomUUID(), phase }
}

function prerequisites() {
    if (!window.isSecureContext || !navigator.locks) throw new Error("Use HTTPS or localhost with Web Locks and site storage enabled.")
    sessionStorage.getItem(logoutKey)
    localStorage.getItem(key)
}

function logoutMarker() {
    return localSignOut ?? sessionStorage.getItem(logoutKey)
}

function setLogoutMarker(token: string) {
    localSignOut = token
    sessionStorage.setItem(logoutKey, token)
}

function clearLogoutMarker() {
    sessionStorage.removeItem(logoutKey)
    localSignOut = undefined
}

function synchronize() {
    try {
        prerequisites()
        seen ??= sessionStorage.getItem(seenKey) ?? undefined
        const record = readRecord()
        if (logoutRetry?.token !== record?.token) logoutRetry = undefined
        if (!record) {
            if (seen) close("locked")
            return
        }
        if (record.phase === "pending") sessionStorage.setItem(continueKey, record.token)
        if (record.phase === "bootstrap-eligible" && rejectedSession === record.token) { close("signed-out"); return }
        if (logoutMarker() === record.token) { close("locked"); return }
        if (record.phase === "bootstrap-eligible") {
            if (view.account?.token === record.token) return
            if (view.state === "checking" && (seen ?? record.token) === record.token && !sessionStorage.getItem(continueKey)) return
            // Keep the retry action for the account the user already confirmed.
            if (view.state === "unavailable" && view.promptToken === record.token) return
            promptContinue(record.token)
        } else if (record.phase === "pending") {
            // The writer may never settle this record; expose the token so the
            // loader can offer a way out instead of spinning forever.
            close("checking", record.token)
        } else close(record.phase)
    } catch {
        close("unavailable")
    }
}

export function enableAccountCoordination() {
    enabled = true
    const suspend = () => {
        document.documentElement.dataset.accountSuspended = "true"
    }
    const resume = () => {
        synchronize()
        if (view.account) delete document.documentElement.dataset.accountSuspended
    }
    const visibility = () => { if (document.hidden) suspend(); else resume() }
    const storage = (event: StorageEvent) => { if (event.key === key || event.key === null) synchronize() }
    window.addEventListener("storage", storage)
    window.addEventListener("pagehide", suspend)
    window.addEventListener("pageshow", resume)
    document.addEventListener("visibilitychange", visibility)
    return () => {
        window.removeEventListener("storage", storage)
        window.removeEventListener("pagehide", suspend)
        window.removeEventListener("pageshow", resume)
        document.removeEventListener("visibilitychange", visibility)
    }
}

export const accountView = () => view
export const initialAccountView = () => initial
export const accountCoordinationEnabled = () => enabled
export function subscribeAccount(listener: () => void) {
    listeners.add(listener)
    return () => { listeners.delete(listener) }
}

export function accountIsCurrent(account: Account | undefined) {
    if (!enabled) return true
    synchronize()
    return Boolean(account && view.account === account && !account.signal.aborted)
}

export function requireAccount(account: Account | undefined) {
    if (!accountIsCurrent(account)) throw retired()
}

async function locked<T>(run: () => Promise<T> | T, signal?: AbortSignal) {
    prerequisites()
    const timeout = new AbortController()
    const deadline = performance.now() + budget
    const timer = setTimeout(() => timeout.abort(expired()), budget)
    const cancel = () => timeout.abort(signal?.reason)
    signal?.addEventListener("abort", cancel, { once: true })
    try {
        signal?.throwIfAborted()
        return await navigator.locks.request(key, { signal: timeout.signal }, () => {
            if (performance.now() >= deadline) timeout.abort(expired())
            timeout.signal.throwIfAborted()
            clearTimeout(timer)
            return run()
        })
    } finally {
        clearTimeout(timer)
        signal?.removeEventListener("abort", cancel)
    }
}

function recordUnderLock(): (AccountRecord & { phase: Exclude<Phase, "pending"> }) | undefined {
    const record = readRecord()
    if (record?.writer || record?.phase === "pending") {
        // The former lock holder cannot settle this exchange after releasing the lock.
        const lockedRecord = { token: record.token, phase: "locked" } as const
        writeRecord(lockedRecord)
        close("locked")
        return lockedRecord
    }
    return record && { ...record, phase: record.phase }
}

function requireWriter(writer: AccountRecord, inFlight: boolean) {
    const record = readRecord()
    if (record?.token === writer.token && record.phase === writer.phase && Boolean(record.writer) === inFlight) return
    synchronize()
    throw retired()
}

async function request(url: string, init: RequestInit, writer?: AccountRecord, validate?: (_text: string) => void) {
    const controller = new AbortController()
    const signal = writer ? undefined : init.signal
    const abort = () => controller.abort(signal?.reason)
    const deadline = performance.now() + budget
    const timer = setTimeout(() => controller.abort(expired()), budget)
    signal?.addEventListener("abort", abort, { once: true })
    try {
        signal?.throwIfAborted()
        if (writer) {
            requireWriter(writer, false)
            writeRecord({ ...writer, writer: true })
        }
        const response = await fetch(url, { ...init, credentials: "include", cache: "no-store", signal: controller.signal })
        const text = await response.text()
        if (performance.now() >= deadline) throw expired()
        controller.signal.throwIfAborted()
        if (response.ok) validate?.(text)
        if (writer) {
            requireWriter(writer, true)
            writeRecord(writer)
        }
        if (!response.ok) throw Object.assign(new Error(text.trim() || "Account request failed."), { status: response.status })
        return text
    } catch (error) {
        const record = writer && readRecord()
        if (record && record.token === writer.token && record.writer) {
            writeRecord({ token: writer.token, phase: "locked" })
            close("locked")
        }
        throw error
    } finally {
        clearTimeout(timer)
        signal?.removeEventListener("abort", abort)
    }
}

function bootstrapCandidate(expected: string | undefined, explicit: boolean, commandToken: string | undefined) {
    let record = recordUnderLock()
    if (!record) {
        if (expected || commandToken) { close("locked"); return }
        record = newRecord("bootstrap-eligible")
        writeRecord(record)
    }
    if (record.phase !== "bootstrap-eligible") { close(record.phase); return }
    if (commandToken && record.token !== commandToken) { synchronize(); return }
    const logout = logoutMarker()
    if (logout === record.token) { close("locked"); return }
    if (!explicit && (logout || sessionStorage.getItem(continueKey) || (expected && expected !== record.token))) {
        promptContinue(record.token)
        return
    }
    if (view.account?.token !== record.token) return record
}

export async function bootstrapAccount(explicit = false, commandToken?: string, signal?: AbortSignal) {
    enabled = true
    // A confirmed token survives a lock timeout before verification starts, so
    // the error screen can retry it instead of asking the user to confirm again.
    let verificationToken: string | undefined = commandToken
    try {
        prerequisites()
        const observed = readRecord()
        if (observed?.phase === "pending") sessionStorage.setItem(continueKey, observed.token)
        const expected = seen ?? sessionStorage.getItem(seenKey) ?? observed?.token
        await locked(async () => {
            const record = bootstrapCandidate(expected, explicit, commandToken)
            if (!record) return
            verificationToken = record.token
            close("checking")
            const user = await readVerifiedUser(signal)
            signal?.throwIfAborted()
            if (readRecord()?.token !== record.token) throw retired()
            const adopting = explicit && Boolean(sessionStorage.getItem(continueKey) || (expected && expected !== record.token))
            openAccount(user, record.token, adopting)
        }, signal)
    } catch (error) {
        if (signal?.aborted) return
        if ((error as { status?: number } | undefined)?.status === 401) {
            rejectedSession = verificationToken
            synchronize()
        } else close("unavailable", verificationToken)
    }
}

async function readVerifiedUser(signal?: AbortSignal) {
    const user = JSON.parse(await request(apiEndpoints.users, { method: "GET", signal })) as User
    if (!user || typeof user.email !== "string") throw new Error("Invalid account response")
    return user
}

export function clearWorkflowCursor() {
    if (location.pathname !== "/") return
    const url = new URL(location.href)
    url.searchParams.delete("cursor")
    history.replaceState(null, "", url)
}

export function finishWorkflowCursorReset(token: string) {
    if (sessionStorage.getItem(workflowCursorResetKey) === token) sessionStorage.removeItem(workflowCursorResetKey)
}

function openAccount(user: User, token: string, resetCursor = false) {
    rejectedSession = undefined
    if (resetCursor) sessionStorage.setItem(workflowCursorResetKey, token)
    const workflowCursorReset = sessionStorage.getItem(workflowCursorResetKey) === token
    if (workflowCursorReset) clearWorkflowCursor()
    clearLogoutMarker()
    sessionStorage.removeItem(continueKey)
    remember(token)
    controller = new AbortController()
    if (!document.hidden) delete document.documentElement.dataset.accountSuspended
    publish({ state: "continue", account: { token, user, signal: controller.signal, workflowCursorReset } })
}

export function leaveAccountView() {
    if (view.account) close("checking")
}

// A protected request rejected the session. Retire the open account so polling
// stops and the next render shows the signed-out recovery route.
export function expireAccount(account: Account | undefined) {
    if (!enabled || !account || view.account !== account) return
    rejectedSession = account.token
    close("signed-out")
}

export function accountIntentIsCurrent(expected: string | undefined) {
    if (!enabled) return true
    try { return captureAccountIntent() === expected } catch { return false }
}

export function captureAccountIntent() {
    prerequisites()
    const value = localStorage.getItem(key)
    try { return readRecord(value)?.token } catch { return "invalid:" + value }
}

function prepareLocalLogout(expected: string | undefined) {
    const account = view.account
    requireAccount(account)
    if (!account || account.token !== expected) throw retired()
    logoutRetry = csrf ? { token: account.token, csrf } : undefined
    close("locked")
    setLogoutMarker(account.token)
}

function finishLogout(pending: AccountRecord) {
    requireWriter(pending, false)
    writeRecord({ token: pending.token, phase: "signed-out" })
    clearLogoutMarker()
    logoutRetry = undefined
    close("signed-out")
}

export async function accountCommand(
    kind: "login" | "signup" | "logout",
    expected: string | undefined,
    init: RequestInit & { email?: string },
    current: () => boolean,
    started?: (_token: string) => void,
) {
    const logout = kind === "logout"
    if (logout) prepareLocalLogout(expected)
    await locked(async () => {
        if (captureAccountIntent() !== expected || !current()) throw retired()
        const original = expected?.startsWith("invalid:") ? undefined : recordUnderLock()
        if (logout && original?.phase !== "bootstrap-eligible") throw retired()
        const originalLogoutCsrf = logoutRetry?.csrf
        logoutRetry = undefined
        const pending = newRecord("pending")
        writeRecord(pending)
        started?.(pending.token)
        close("checking")
        let logoutCsrf = ""
        try {
            const { email, ...requestOptions } = init
            const headers = new Headers(init.headers)
            headers.set("Content-Type", "application/json")
            if (logout) {
                logoutCsrf = await requestCsrf(pending)
                headers.set("X-CSRF-Token", logoutCsrf)
            }
            await request(apiEndpoints.auth[kind], { ...requestOptions, method: "POST", headers }, pending)
            if (logout) {
                finishLogout(pending)
                return
            }
            const user = await verifySignedInUser(email)
            requireWriter(pending, false)
            const local = current()
            if (!local) sessionStorage.setItem(continueKey, pending.token)
            writeRecord({ token: pending.token, phase: "bootstrap-eligible" })
            if (local) openAccount(user, pending.token, true)
            else close("continue", pending.token)
        } catch (error) {
            if (!accountIntentIsCurrent(pending.token)) throw error
            if (!logout && authWasRejected(error)) {
                // The gateway rejects these requests before changing cookies.
                const restored = original ?? { token: pending.token, phase: "signed-out" as const }
                writeRecord(restored)
                started?.(restored.token)
                if (restored.phase === "bootstrap-eligible") {
                    sessionStorage.setItem(continueKey, restored.token)
                    synchronize()
                } else close(restored.phase)
                throw error
            }
            // An ingress rejection before CSRF refresh leaves the original cookie pair in place.
            const retryCsrf = logoutCsrf || ((error as { status?: number } | undefined)?.status === 429 ? originalLogoutCsrf : undefined)
            if (logout && retryCsrf && logoutWasRejected(error)) {
                logoutRetry = { token: pending.token, csrf: retryCsrf, unrefreshed: !logoutCsrf }
                setLogoutMarker(pending.token)
            }
            writeRecord({ token: pending.token, phase: "locked" })
            close("locked")
            throw error
        }
    })
}

async function verifySignedInUser(email: string | undefined) {
    try {
        const user = await readVerifiedUser()
        if (user.email === email?.trim().toLowerCase()) return user
    } catch {
        // The browser may have rejected the session cookie or failed to verify it.
    }
    throw new Error("Sign-in completed, but the session could not be verified. Reconnect to try again.")
}

function authWasRejected(error: unknown) {
    const status = (error as { status?: number } | undefined)?.status
    return status !== undefined && [400, 401, 403, 409, 422, 429].includes(status)
}

function logoutWasRejected(error: unknown) {
    const status = (error as { status?: number } | undefined)?.status
    return status === 400 || status === 403 || status === 429
}

export async function retryAccountLogout(started?: (_token: string) => void) {
    const intent = logoutRetry
    if (!intent) throw retired()
    await locked(async () => {
        const original = recordUnderLock()
        if (logoutRetry !== intent || original?.token !== intent.token || original.phase === "signed-out" || logoutMarker() !== intent.token) throw retired()
        // A queued sign-in captured the old token before this cookie writer acquired the lock.
        const pending = newRecord("pending")
        logoutRetry = undefined
        setLogoutMarker(pending.token)
        writeRecord(pending)
        started?.(pending.token)
        close("checking")
        try {
            await request(apiEndpoints.auth.logout, { method: "POST", headers: { "X-CSRF-Token": intent.csrf } }, pending)
            finishLogout(pending)
        } catch (error) {
            if (!accountIntentIsCurrent(pending.token)) throw error
            // An unrefreshed token can be expired; only a fresh rate limit permits reusing it.
            if (logoutWasRejected(error) && (!intent.unrefreshed || (error as { status?: number }).status === 429)) {
                logoutRetry = { ...intent, token: pending.token }
            }
            writeRecord({ token: pending.token, phase: "locked" })
            close("locked")
            throw error
        }
    })
}

async function requestCsrf(record: AccountRecord) {
    let token = ""
    await request(apiEndpoints.auth.csrf, { method: "GET" }, record, (text) => {
        const response: unknown = JSON.parse(text)
        if (!response || typeof response !== "object" || !("csrfToken" in response) ||
            typeof response.csrfToken !== "string" || !response.csrfToken) {
            throw new Error("CSRF token could not be verified.")
        }
        token = response.csrfToken
    })
    return token
}

export async function accountCsrf(account: Account, signal?: AbortSignal | null) {
    requireAccount(account)
    return locked(async () => {
        const record = recordUnderLock()
        requireAccount(account)
        try {
            csrf = await requestCsrf(record!)
        } catch (error) {
            // A rejected session must retire the account for direct callers too,
            // not only requests that pass through the API client.
            if ((error as { status?: number }).status === 401) expireAccount(account)
            throw error
        }
        requireAccount(account)
        return csrf
    }, signal ?? account.signal)
}


export async function saveForAccount(account: Account | undefined, save: () => void) {
    if (!enabled) return save()
    return locked(() => {
        recordUnderLock()
        requireAccount(account)
        save()
    }, account?.signal)
}
