"use client"

import { useSyncExternalStore } from "react"
import type { QueryClient } from "@tanstack/react-query"

import { fetchApiJson } from "@/lib/api/client"
import { apiEndpoints } from "@/lib/api/endpoints"
import { queryKeys } from "@/lib/api/query-keys"
import type { User } from "@/features/users/types"

const budget = 10_000
const stores = new WeakMap<QueryClient, ReturnType<typeof createStore>>()

export async function notificationAction<T>(signal: AbortSignal, run: (_signal: AbortSignal, _checkBudget: () => void) => Promise<T>) {
    signal.throwIfAborted()
    const controller = new AbortController()
    const retire = () => controller.abort(signal.reason)
    signal.addEventListener("abort", retire, { once: true })
    const deadline = performance.now() + budget
    const expire = () => controller.abort(new DOMException("Notification request timed out", "TimeoutError"))
    const checkBudget = () => {
        if (performance.now() >= deadline) expire()
        controller.signal.throwIfAborted()
    }
    const timeout = setTimeout(expire, budget)
    try {
        return await run(controller.signal, checkBudget)
    } finally {
        clearTimeout(timeout)
        signal.removeEventListener("abort", retire)
    }
}

function createStore(client: QueryClient) {
    let lifetime = new AbortController()
    let snapshot = { revision: 0, phase: "idle" as "idle" | "checking" | "unavailable", uncertain: false, writing: false, markUncertain: false, session: lifetime.signal, user: undefined as User | undefined }
    let target: string | undefined
    let recovery = new AbortController()
    let timer: ReturnType<typeof setTimeout> | undefined
    let markTimer: ReturnType<typeof setTimeout> | undefined
    let pending: Promise<void> | undefined
    const listeners = new Set<() => void>()

    function publish(change: Partial<typeof snapshot>, rotate = false) {
        if (rotate) {
            const filters = { queryKey: queryKeys.notifications }
            void client.cancelQueries(filters)
            client.removeQueries(filters)
        }
        snapshot = { ...snapshot, ...change, revision: snapshot.revision + Number(rotate) }
        listeners.forEach((listener) => listener())
    }

    function observe(user: User, reconciled = false) {
        if (!user || typeof user.email !== "string") throw new Error("Invalid User response")
        const previous = snapshot.user
        const replaced = previous !== undefined && previous.email !== user.email
        if (replaced) {
            lifetime.abort()
            lifetime = new AbortController()
            stopRecovery()
            clearTimeout(markTimer)
            target = undefined
        }
        const resolved = target === user.notification_preference
        if (resolved) {
            target = undefined
            clearTimeout(timer)
        }
        const reopen = reconciled || replaced || snapshot.phase === "unavailable"
        publish({
            user,
            session: lifetime.signal,
            phase: reopen ? "idle" : snapshot.phase,
            writing: !replaced && snapshot.writing,
            uncertain: !replaced && !resolved && snapshot.uncertain,
            markUncertain: !replaced && snapshot.markUncertain,
        }, reopen || previous?.notification_preference !== user.notification_preference)
    }

    function stopRecovery() {
        clearTimeout(timer)
        recovery.abort()
        recovery = new AbortController()
        pending = undefined
    }

    function reconcile() {
        if (pending) return pending
        const signal = recovery.signal
        void client.cancelQueries({ queryKey: queryKeys.user, exact: true })
        publish({ phase: "checking" }, snapshot.phase === "idle")
        pending = notificationAction(signal, async (signal, checkBudget) => {
            const user = await fetchApiJson<User>(apiEndpoints.users, "failed to verify notification preference", { signal })
            checkBudget()
            return user
        }).then((user) => {
            if (signal.aborted) return
            observe(user, true)
            client.setQueryData(queryKeys.user, user)
        }).catch(() => {
            if (!signal.aborted) publish({ phase: "unavailable" })
        }).finally(() => {
            if (!signal.aborted) pending = undefined
        })
        return pending
    }

    return {
        subscribe(listener: () => void) {
            listeners.add(listener)
            return () => { listeners.delete(listener) }
        },
        snapshot: () => snapshot,
        observe,
        retry: () => {
            if (snapshot.writing) return
            clearTimeout(timer)
            return reconcile()
        },
        async preference(session: AbortSignal, requested: string, write: (_signal: AbortSignal, _beforeDispatch: () => void) => Promise<unknown>) {
            session.throwIfAborted()
            if (snapshot.writing) return false
            stopRecovery()
            target = undefined
            publish({ writing: true, phase: "checking", uncertain: false }, true)
            void client.cancelQueries({ queryKey: queryKeys.user, exact: true })
            let dispatched = false
            try {
                await notificationAction(session, (signal, checkBudget) => write(signal, () => {
                    checkBudget()
                    dispatched = true
                }))
            } catch (error) {
                if (!session.aborted && dispatched && isUnknownWrite(error)) {
                    target = requested
                    publish({ uncertain: true })
                }
                throw error
            } finally {
                if (!session.aborted) {
                    await reconcile()
                    if (!session.aborted) {
                        publish({ writing: false })
                        if (snapshot.uncertain) timer = setTimeout(() => { void reconcile() }, budget)
                    }
                }
            }
            return true
        },
        markSettled(session: AbortSignal, unknown: boolean) {
            if (session.aborted) return
            publish(unknown ? { markUncertain: true } : {}, true)
            if (unknown) {
                clearTimeout(markTimer)
                markTimer = setTimeout(() => publish({ markUncertain: false }, true), budget)
            }
        },
        reset() {
            lifetime.abort()
            lifetime = new AbortController()
            stopRecovery()
            clearTimeout(markTimer)
            target = undefined
            publish({ phase: "idle", uncertain: false, writing: false, markUncertain: false, session: lifetime.signal, user: undefined }, true)
        },
    }
}

export function isUnknownWrite(error: unknown) {
    return !hasHttpStatus(error) || error.status === 408 || error.status >= 500
}

function hasHttpStatus(error: unknown): error is { status: number } {
    return typeof error === "object" && error !== null && "status" in error && typeof error.status === "number"
}

export function notificationStore(client: QueryClient) {
    let store = stores.get(client)
    if (!store) {
        store = createStore(client)
        stores.set(client, store)
    }
    return store
}

export function useNotificationView(client: QueryClient) {
    const store = notificationStore(client)
    return useSyncExternalStore(store.subscribe, store.snapshot, store.snapshot)
}
