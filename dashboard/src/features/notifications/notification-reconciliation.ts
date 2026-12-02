"use client"

import { useSyncExternalStore } from "react"
import type { QueryClient } from "@tanstack/react-query"

import { fetchApiJson } from "@/lib/api/client"
import { apiEndpoints } from "@/lib/api/endpoints"
import { queryKeys } from "@/lib/api/query-keys"
import type { User } from "@/features/users/types"

const budget = 10_000
const stores = new WeakMap<QueryClient, ReturnType<typeof createStore>>()

export async function notificationAction<T>(signal: AbortSignal, run: (_signal: AbortSignal) => Promise<T>) {
    signal.throwIfAborted()
    const controller = new AbortController()
    const retire = () => controller.abort(signal.reason)
    signal.addEventListener("abort", retire, { once: true })
    const timeout = setTimeout(() => controller.abort(new DOMException("Notification request timed out", "TimeoutError")), budget)
    try {
        return await run(controller.signal)
    } finally {
        clearTimeout(timeout)
        signal.removeEventListener("abort", retire)
    }
}

function createStore(client: QueryClient) {
    let lifetime = new AbortController()
    let snapshot = { revision: 0, phase: "idle" as "idle" | "checking" | "unavailable", uncertain: false, writing: false, markUncertain: false, session: lifetime.signal }
    let observed: User | undefined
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

    function observe(user: User) {
        const changed = observed && (observed.email !== user.email ||
            observed.notification_preference !== user.notification_preference)
        observed = user
        if (changed) publish({}, true)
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
        publish({ phase: "checking" })
        pending = notificationAction(signal, (signal) =>
            fetchApiJson<User>(apiEndpoints.users, "failed to verify notification preference", { signal }),
        ).then((user) => {
            if (signal.aborted) return
            observe(user)
            client.setQueryData(queryKeys.user, user)
            publish({ phase: "idle" }, true)
        }, () => {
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
        session: () => lifetime.signal,
        observe,
        retry: () => { if (!snapshot.writing) return reconcile() },
        async preference(session: AbortSignal, write: (_signal: AbortSignal, _beforeDispatch: () => void) => Promise<unknown>) {
            session.throwIfAborted()
            if (snapshot.writing) return false
            stopRecovery()
            publish({ writing: true, phase: "checking", uncertain: false }, true)
            void client.cancelQueries({ queryKey: queryKeys.user, exact: true })
            let dispatched = false
            try {
                await notificationAction(session, (signal) => write(signal, () => { dispatched = true }))
            } catch (error) {
                if (!session.aborted) publish({ uncertain: dispatched && isUnknownWrite(error) })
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
                markTimer = setTimeout(() => publish({}, true), budget)
            }
        },
        reset() {
            lifetime.abort()
            lifetime = new AbortController()
            stopRecovery()
            clearTimeout(markTimer)
            observed = undefined
            publish({ phase: "idle", uncertain: false, writing: false, markUncertain: false, session: lifetime.signal }, true)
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
