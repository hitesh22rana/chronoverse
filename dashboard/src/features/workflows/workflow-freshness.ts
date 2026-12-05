"use client"

import { useCallback, useSyncExternalStore } from "react"
import { useQueryClient, type QueryClient, type QueryFilters } from "@tanstack/react-query"

import { accountIsCurrent, accountView } from "@/features/auth/account-coordination"
import { queryKeys } from "@/lib/api/query-keys"

function createWorkflowState() {
    let session = new AbortController()
    let snapshot = {
        retired: new Map<string, boolean>(),
        revisions: new Map<string, number>(),
        generation: 0,
        sessionSignal: session.signal,
    }
    const listeners = new Set<() => void>()
    const resources = new Map<string, AbortController>()
    const notify = () => { listeners.forEach((listener) => listener()) }

    return {
        subscribe(listener: () => void) {
            listeners.add(listener)
            return () => { listeners.delete(listener) }
        },
        snapshot: () => snapshot,
        reset() {
            const previousSession = session
            session = new AbortController()
            snapshot = {
                retired: new Map(),
                revisions: new Map(),
                generation: snapshot.generation + 1,
                sessionSignal: session.signal,
            }
            previousSession.abort()
            resources.forEach((resource) => resource.abort())
            resources.clear()
            notify()
        },
        signal(id: string) {
            let resource = resources.get(id)
            if (!resource) {
                resource = new AbortController()
                resources.set(id, resource)
            }
            return resource.signal
        },
        restore(ids: Iterable<string>) {
            let next: Map<string, boolean> | undefined
            for (const id of ids) {
                if (snapshot.retired.get(id) !== false) continue
                next ??= new Map(snapshot.retired)
                next.delete(id)
            }
            if (!next) return
            snapshot = { ...snapshot, retired: next }
            notify()
        },
        retire(id: string, deleted: boolean) {
            const { retired, revisions } = snapshot
            snapshot = {
                ...snapshot,
                retired: new Map(retired).set(id, deleted),
                revisions: new Map(revisions).set(id, (revisions.get(id) ?? 0) + 1),
            }
            resources.get(id)?.abort()
            resources.delete(id)
            notify()
        },
    }
}

const states = new WeakMap<QueryClient, ReturnType<typeof createWorkflowState>>()

export function resetWorkflowSession(client: QueryClient) {
    states.get(client)?.reset()
}

export function useWorkflowRetirement() {
    const client = useQueryClient()
    let state = states.get(client)
    if (!state) {
        state = createWorkflowState()
        states.set(client, state)
    }
    const snapshot = useSyncExternalStore(state.subscribe, state.snapshot, state.snapshot)
    const account = accountView().account
    const generation = snapshot.generation
    const isSessionCurrent = useCallback(() => generation === state.snapshot().generation && accountIsCurrent(account), [state, generation, account])
    return { ...snapshot, state, isSessionCurrent }
}

export function useWorkflowScope(id: string) {
    const client = useQueryClient()
    const { state, retired, revisions, generation, isSessionCurrent } = useWorkflowRetirement()
    const revision = revisions.get(id) ?? 0
    const sameScope = useCallback(() => isSessionCurrent() && Boolean(id) && revision === (state.snapshot().revisions.get(id) ?? 0),
        [state, id, revision, isSessionCurrent])
    const isCurrent = useCallback(() => sameScope() && !state.snapshot().retired.has(id), [sameScope, state, id])
    const signal = useCallback(() => isCurrent() ? state.signal(id) : AbortSignal.abort(), [state, id, isCurrent])
    const available = Boolean(id) && !retired.has(id)
    const canRead = () => sameScope() && state.snapshot().retired.get(id) !== true
    return {
        id,
        sessionGeneration: generation,
        available,
        readable: Boolean(id) && retired.get(id) !== true,
        canRead,
        isSessionCurrent,
        async read<T>(key: readonly unknown[], signal: AbortSignal, fetch: () => Promise<T>) {
            if (!canRead()) throw new DOMException("Workflow is unavailable", "AbortError")
            const result = await fetch()
            if (signal.aborted || !canRead()) throw new DOMException("Workflow is unavailable", "AbortError")
            if (state.snapshot().retired.get(id) === false) {
                client.setQueryData(key, result)
                state.restore([id])
            }
            return result
        },
        isCurrent,
        signal,
        retire: (deleted: boolean) => state.retire(id, deleted),
        requireCurrent() {
            if (!isCurrent()) throw new DOMException("Workflow is unavailable", "AbortError")
        },
        queryKey: (key: readonly unknown[]) => available ? key : ["unavailable-workflow", ...key],
    }
}

export type WorkflowScope = ReturnType<typeof useWorkflowScope>

const workflowFamilies = new Set([
    "workflow",
    "workflow-analytics",
    "workflow-jobs",
    "job-details",
    "job-logs",
    "job-logs/search",
])

export function workflowDescendants(id: string): QueryFilters {
    return { predicate: ({ queryKey }) => queryKey[1] === id && workflowFamilies.has(String(queryKey[0])) }
}

export async function refreshQueries(client: QueryClient, filters: QueryFilters, eligible: () => boolean) {
    await client.cancelQueries(filters)
    if (eligible()) await client.invalidateQueries(filters)
}

export function refreshWorkflowEdit(client: QueryClient, id: string, includeAnalytics: boolean, eligible: () => boolean) {
    return refreshQueries(client, {
        predicate: ({ queryKey: [family, owner], state }) => {
            if (family === "workflows" || (includeAnalytics && family === queryKeys.userAnalytics[0])) return true
            if (owner !== id) return false
            if (family === "workflow" || family === "workflow-jobs") return true
            if (family !== "job-details") return false
            const status = (state.data as { status?: string } | undefined)?.status
            return !status || ["PENDING", "QUEUED", "RUNNING"].includes(status)
        },
    }, eligible)
}
