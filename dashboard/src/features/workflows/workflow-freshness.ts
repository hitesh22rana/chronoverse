"use client"

import { useCallback, useSyncExternalStore } from "react"
import { useQueryClient, type QueryClient, type QueryFilters } from "@tanstack/react-query"

import { queryKeys } from "@/lib/api/query-keys"

function createWorkflowState() {
    let retired = new Map<string, boolean>()
    let generation = 0
    let session = new AbortController()
    const listeners = new Set<() => void>()
    const resources = new Map<string, AbortController>()
    const revisions = new Map<string, number>()

    return {
        subscribe(listener: () => void) {
            listeners.add(listener)
            return () => { listeners.delete(listener) }
        },
        snapshot: () => retired,
        generation: () => generation,
        revision: (id: string) => revisions.get(id) ?? 0,
        sessionSignal: () => session.signal,
        reset() {
            generation++
            session.abort()
            session = new AbortController()
            retired = new Map()
            resources.forEach((resource) => resource.abort())
            resources.clear()
            revisions.clear()
            listeners.forEach((listener) => listener())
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
                if (retired.get(id) !== false) continue
                next ??= new Map(retired)
                next.delete(id)
            }
            if (!next) return
            retired = next
            listeners.forEach((listener) => listener())
        },
        retire(id: string, deleted: boolean) {
            revisions.set(id, (revisions.get(id) ?? 0) + 1)
            retired = new Map(retired).set(id, deleted)
            resources.get(id)?.abort()
            resources.delete(id)
            listeners.forEach((listener) => listener())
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
    const retired = useSyncExternalStore(state.subscribe, state.snapshot, state.snapshot)
    const owner = state.generation()
    const isSessionCurrent = useCallback(() => owner === state.generation(), [state, owner])
    return { retired, state, isSessionCurrent, sessionSignal: state.sessionSignal() }
}

export function useWorkflowScope(id: string) {
    const client = useQueryClient()
    const { state, retired, isSessionCurrent } = useWorkflowRetirement()
    const revision = state.revision(id)
    const sameScope = useCallback(() => isSessionCurrent() && Boolean(id) && revision === state.revision(id),
        [state, id, revision, isSessionCurrent])
    const isCurrent = useCallback(() => sameScope() && !state.snapshot().has(id), [sameScope, state, id])
    const signal = useCallback(() => isCurrent() ? state.signal(id) : AbortSignal.abort(), [state, id, isCurrent])
    const available = Boolean(id) && !retired.has(id)
    const canRead = () => sameScope() && state.snapshot().get(id) !== true
    return {
        id,
        sessionGeneration: state.generation(),
        available,
        readable: Boolean(id) && retired.get(id) !== true,
        canRead,
        isSessionCurrent,
        async read<T>(key: readonly unknown[], signal: AbortSignal, fetch: () => Promise<T>) {
            if (!canRead()) throw new DOMException("Workflow is unavailable", "AbortError")
            const result = await fetch()
            if (signal.aborted || !canRead()) throw new DOMException("Workflow is unavailable", "AbortError")
            if (state.snapshot().get(id) === false) {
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
