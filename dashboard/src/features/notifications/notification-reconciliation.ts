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

function createRecovery(start: () => void, accept: (_user: User) => void, fail: () => void) {
    let controller = new AbortController()
    let pending: Promise<void> | undefined

    return {
        cancel() {
            controller.abort()
            controller = new AbortController()
            pending = undefined
        },
        read() {
            if (pending) return pending
            const signal = controller.signal
            start()
            pending = notificationAction(signal, async (signal, checkBudget) => {
                const user = await fetchApiJson<User>(apiEndpoints.users, "failed to verify notification preference", { signal })
                checkBudget()
                accept(user)
            }).catch(() => {
                if (!signal.aborted) fail()
            }).finally(() => {
                if (!signal.aborted) pending = undefined
            })
            return pending
        },
    }
}

function finishPreference(
    failure: { error: unknown } | undefined,
    snapshot: { user?: User; phase: string },
    requested: string,
    session: AbortSignal,
) {
    if (failure && (session.aborted || snapshot.phase !== "idle" || snapshot.user?.notification_preference !== requested)) {
        throw failure.error
    }
    return true
}

function recordPreferenceWrite(unresolved: Map<string, boolean>, requested: string, unknown: boolean) {
    const olderWrite = unresolved.has(requested)
    // A matching read cannot distinguish the older write from this one.
    if (unknown || olderWrite) unresolved.set(requested, olderWrite)
}

function resolveObservedPreference(unresolved: Map<string, boolean>, observed: string) {
    if (!unresolved.get(observed)) unresolved.delete(observed)
}

function createStore(client: QueryClient) {
    let lifetime = new AbortController()
    let snapshot = { revision: 0, phase: "idle" as "idle" | "checking" | "unavailable", uncertain: false, writing: false, markUncertain: false, session: lifetime.signal, user: undefined as User | undefined }
    const unresolvedPreferences = new Map<string, boolean>()
    let timer: ReturnType<typeof setTimeout> | undefined
    let markTimer: ReturnType<typeof setTimeout> | undefined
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
            unresolvedPreferences.clear()
        }
        resolveObservedPreference(unresolvedPreferences, user.notification_preference)
        const uncertain = unresolvedPreferences.size > 0
        if (!uncertain) {
            clearTimeout(timer)
            timer = undefined
        }
        const reopen = reconciled || replaced || snapshot.phase === "unavailable"
        publish({
            user,
            session: lifetime.signal,
            phase: reopen ? "idle" : snapshot.phase,
            writing: !replaced && snapshot.writing,
            uncertain,
            markUncertain: !replaced && snapshot.markUncertain,
        }, reopen || previous?.notification_preference !== user.notification_preference)
    }

    const recovery = createRecovery(
        () => {
            void client.cancelQueries({ queryKey: queryKeys.user, exact: true })
            publish({ phase: "checking" }, snapshot.phase === "idle")
        },
        (user) => {
            observe(user, true)
            client.setQueryData(queryKeys.user, user)
        },
        () => publish({ phase: "unavailable" }),
    )

    function stopRecovery() {
        clearTimeout(timer)
        timer = undefined
        recovery.cancel()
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
            return recovery.read()
        },
        async preference(session: AbortSignal, requested: string, write: (_signal: AbortSignal, _beforeDispatch: () => void) => Promise<unknown>) {
            session.throwIfAborted()
            if (snapshot.writing) return false
            const carryFollowUp = timer !== undefined
            stopRecovery()
            publish({ writing: true, phase: "checking" }, true)
            void client.cancelQueries({ queryKey: queryKeys.user, exact: true })
            let dispatched = false
            let failure: { error: unknown } | undefined
            try {
                await notificationAction(session, (signal, checkBudget) => write(signal, () => {
                    checkBudget()
                    dispatched = true
                }))
                if (!session.aborted) recordPreferenceWrite(unresolvedPreferences, requested, false)
            } catch (error) {
                if (!session.aborted && dispatched && isUnknownWrite(error)) {
                    recordPreferenceWrite(unresolvedPreferences, requested, true)
                    publish({ uncertain: true })
                    failure = { error }
                } else {
                    throw error
                }
            } finally {
                if (!session.aborted) {
                    await recovery.read()
                    if (!session.aborted) {
                        publish({ writing: false })
                        if (carryFollowUp || snapshot.uncertain) {
                            timer = setTimeout(() => {
                                timer = undefined
                                void recovery.read()
                            }, budget)
                        }
                    }
                }
            }
            return finishPreference(failure, snapshot, requested, session)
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
            unresolvedPreferences.clear()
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
