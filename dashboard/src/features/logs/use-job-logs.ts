"use client"

import {
    accountIsCurrent,
    accountView,
    requireAccount,
    saveForAccount,
} from "@/features/auth/account-coordination"
import {
    useCallback,
    useEffect,
    useEffectEvent,
    useLayoutEffect,
    useRef,
    useState,
    useSyncExternalStore,
} from "react"
import {
    usePathname,
    useRouter,
    useSearchParams,
} from "next/navigation"
import {
    useInfiniteQuery,
    useMutation,
    useQueryClient,
    type QueryClient,
    type QueryKey,
    type QueryState,
    type UseInfiniteQueryResult,
} from "@tanstack/react-query"
import { toast } from "sonner"

import { useWorkflowScope, type WorkflowScope } from "@/features/workflows/workflow-freshness"
import { useWorkflowDetails } from "@/features/workflows/use-workflow-details"
import type { Workflow } from "@/features/workflows/types"

import { fetchApi, fetchApiJson } from "@/lib/api/client"
import { apiEndpoints, withQuery } from "@/lib/api/endpoints"
import { queryKeys } from "@/lib/api/query-keys"
import type {
    DownloadLogsFormat,
    JobLog,
    JobLogsResponse,
    LiveJobLog,
} from "@/features/logs/types"
import {
    getDownloadFilename,
    logsFromPages,
    mergeLiveLogs,
    normalizeJobLog,
    type JobLogWire,
} from "@/features/logs/log-data"
import { readLogDownload } from "@/features/logs/log-download"
import { buildLogViewerUrl } from "@/features/logs/log-line-selection"

type DownloadLogsOptions = {
    filename: string
    format: DownloadLogsFormat
}

const logDownloadLimitBytes = 8 * 1024 * 1024

const kindsWithLogs = ['CONTAINER']
const statusesWithLogs = ['RUNNING', 'COMPLETED', 'FAILED', 'CANCELED']

export function useJobLogs(routeWorkflowId: string, routeJobId: string, jobStatus: string) {
    const workflowId = routeWorkflowId.toLowerCase()
    const jobId = routeJobId.toLowerCase()
    const scope = useWorkflowScope(workflowId)
    const queryClient = useQueryClient()
    const { workflow, isLoading: isWorkflowLoading, fetchStatus: workflowFetchStatus } = useWorkflowDetails(workflowId)
    const filters = useLogFilters()
    const { searchQuery, streamFilter, updateSearchQuery, applyStreamFilter, getSearchQueryParams } = filters

    const { hasLogs, workflowKind, isRetentionDisabled, isLogsUnsupportedForKind, shouldFetch } =
        logAvailability(workflow, jobStatus)
    const canFetch = scope.available && shouldFetch && Boolean(jobId)
    const { retainedKey, activeKey, activeQuery, retainedError, searchError } = useLogPageQueries(
        scope, jobId, jobStatus, filters, canFetch, shouldFetch,
    )

    const streaming = canFetch && jobStatus === "RUNNING" && !getSearchQueryParams
    const sseURL = apiEndpoints.workflows.jobs.logEvents(workflowId, jobId)
    const liveLogs = useLiveJobLogs(sseURL, scope.signal, streaming, retainedKey)
    const download = useLogDownload(scope, jobId, searchQuery, streamFilter, getSearchQueryParams)

    useEffect(() => {
        if (!scope.available) return
        if (searchError instanceof Error) {
            toast.error(searchError.message)
        }
        if (retainedError instanceof Error) {
            toast.error(retainedError.message)
        }
    }, [searchError, retainedError, scope.available])

    const { fetchNextPage, refreshLogs } = useLogPagination(
        activeKey,
        activeQuery,
        scope.isCurrent,
        canFetch,
    )
    const query = scope.available && hasLogs ? activeQuery : {
        data: undefined,
        isLoading: false,
        error: null,
        isFetchingNextPage: false,
        fetchStatus: "idle",
        hasNextPage: false,
    }
    const pages = query.data?.pages
    const logs = logsFromPages(pages)
    const readCount = useCompletedLogReads(queryClient, activeKey)

    return {
        logs: liveLogs.length ? mergeLiveLogs(logs, liveLogs) : logs,
        isLoading: query.isLoading,
        error: query.error,
        fetchNextPage,
        canRefreshLogs: canFetch,
        refreshLogs,
        isFetchingNextPage: query.isFetchingNextPage,
        isLogReadPending: query.fetchStatus !== "idle" || workflowFetchStatus === "paused",
        hasSuccessfulLogRead: canFetch && activeQuery.isSuccess,
        liveRead: streaming ? pages : null,
        liveLogs,
        // A successful read advances this count even when all page objects are reused.
        readCount,
        isCurrentLogRead: () => {
            // Scroll callbacks can run before React receives the query update.
            const state = queryClient.getQueryState(activeKey)
            return state?.status === "success" && state.fetchStatus === "idle" && state.dataUpdateCount === readCount
        },
        hasNextPage: query.hasNextPage,
        searchQuery,
        updateSearchQuery: (value: string) => { if (scope.isCurrent()) updateSearchQuery(value) },
        streamFilter,
        applyStreamFilter: (value: string) => { if (scope.isCurrent()) applyStreamFilter(value) },
        downloadLogsMutation: { mutate: download.mutate },
        isDownloadLogsMutationLoading: download.isPending,
        isRetentionDisabled,
        isLogsUnsupportedForKind,
        workflowKind,
        isWorkflowLoading,
    }
}

function useLogPageQueries(
    scope: WorkflowScope,
    jobId: string,
    jobStatus: string,
    { searchQuery, streamFilter, getSearchQueryParams }: ReturnType<typeof useLogFilters>,
    canFetch: boolean,
    shouldFetch: boolean,
) {
    const workflowId = scope.id
    const logsURL = apiEndpoints.workflows.jobs.logs(workflowId, jobId)
    const searchURL = apiEndpoints.workflows.jobs.searchLogs(workflowId, jobId)
    const retainedKey = scope.queryKey(queryKeys.job.logs(workflowId, jobId, jobStatus))
    const searchKey = scope.queryKey(queryKeys.job.logSearch(workflowId, jobId, jobStatus, searchQuery, streamFilter))

    // Retained logs are newest-first; fetching the next page loads older logs.
    const jobLogsInfiniteQuery = useInfiniteQuery<JobLogsResponse, Error>({
        queryKey: retainedKey,
        queryFn: async ({ pageParam, signal }) => {
            scope.requireCurrent()
            const res = await fetchLogPage(logsURL, pageParam, signal)

            return retainedLogPage(res)
        },
        initialPageParam: null,
        getNextPageParam: (lastPage) => lastPage?.cursor || null,
        refetchOnMount: "always",
        enabled: canFetch && !getSearchQueryParams,
    })

    const jobLogsSearchInfiniteQuery = useInfiniteQuery<JobLogsResponse, Error>({
        queryKey: searchKey,
        queryFn: async ({ pageParam, signal }) => {
            scope.requireCurrent()
            const res = await fetchLogPage(searchURL, pageParam, signal, getSearchQueryParams)

            return searchedLogPage(res, workflowId, jobId)
        },
        initialPageParam: null,
        getNextPageParam: (lastPage) => lastPage?.cursor || null,
        refetchOnMount: "always",
        enabled: canFetch && Boolean(getSearchQueryParams),
    });

    const isSearching = shouldFetch && Boolean(getSearchQueryParams)
    const activeQuery = isSearching ? jobLogsSearchInfiniteQuery : jobLogsInfiniteQuery
    const activeKey = isSearching ? searchKey : retainedKey
    return {
        retainedKey,
        activeKey,
        activeQuery,
        retainedError: jobLogsInfiniteQuery.error,
        searchError: jobLogsSearchInfiniteQuery.error,
    }
}

type NextLogPage = UseInfiniteQueryResult<unknown, Error>["fetchNextPage"]

function useLogPagination(
    key: QueryKey,
    query: Pick<UseInfiniteQueryResult<unknown, Error>, "fetchNextPage" | "refetch">,
    isCurrent: () => boolean,
    enabled: boolean,
) {
    const client = useQueryClient()
    const dataset = JSON.stringify(key)
    const active = useRef<{ dataset: string; pending?: Promise<void>; refresh?: Promise<unknown> } | null>(null)

    useLayoutEffect(() => {
        if (enabled) active.current = { dataset }
        return () => { active.current = null }
    }, [dataset, enabled, isCurrent])

    function currentView() {
        const view = active.current
        return view?.dataset === dataset && isCurrent() ? view : undefined
    }

    function refreshLogs() {
        const view = currentView()
        if (!view || view.refresh) return view?.refresh
        const refresh = async () => {
            while (currentView() === view) {
                const fetchStatus = client.getQueryState(key)?.fetchStatus
                const result = await query.refetch({ cancelRefetch: false })
                if (fetchStatus !== "fetching" && fetchStatus !== "paused") return result
            }
        }
        view.refresh = (view.pending ? view.pending.then(refresh) : refresh())
            .finally(() => { view.refresh = undefined })
        return view.refresh
    }

    async function fetchNextPage() {
        const view = currentView()
        if (!view) return
        if (!view.pending) {
            view.pending = fetchNextLogPage(
                () => client.getQueryState(key),
                query.fetchNextPage,
                () => currentView() === view,
            ).finally(() => { view.pending = undefined })
        }
        await view.pending
    }

    return { fetchNextPage, refreshLogs }
}

async function fetchNextLogPage(
    readState: () => QueryState | undefined,
    fetchPage: NextLogPage,
    isCurrent: () => boolean,
) {
    while (isCurrent()) {
        const state = readState()
        const joiningRefresh = state && state.fetchStatus !== "idle" && state.fetchMeta?.fetchMore?.direction !== "forward"
        const result = await fetchPage({ cancelRefetch: false })
        if (!joiningRefresh || result.isError || !result.hasNextPage) return
    }
}

function logAvailability(workflow: Workflow | undefined, jobStatus: string) {
    const hasLogs = statusesWithLogs.includes(jobStatus)
    const workflowKind = workflow?.kind ?? ""
    const supportsLogs = kindsWithLogs.includes(workflowKind)
    const isRetentionDisabled = supportsLogs && !workflow?.log_retention
    return {
        hasLogs,
        workflowKind,
        isRetentionDisabled,
        isLogsUnsupportedForKind: Boolean(workflow) && !supportsLogs,
        shouldFetch: supportsLogs && Boolean(workflow?.log_retention) && hasLogs,
    }
}

function useCompletedLogReads(client: QueryClient, key: QueryKey) {
    const cache = client.getQueryCache()
    const subscribe = useCallback((onChange: () => void) => cache.subscribe(onChange), [cache])
    const getSnapshot = () => completedLogReads(client, key)
    return useSyncExternalStore(subscribe, getSnapshot, getSnapshot)
}

function completedLogReads(client: QueryClient, key: QueryKey) {
    return client.getQueryState(key)?.dataUpdateCount ?? 0
}

function useLiveJobLogs(sseURL: string, resourceSignal: () => AbortSignal, enabled: boolean, retainedKey: QueryKey) {
    const client = useQueryClient()
    const readCountAtArrival = useEffectEvent(() => completedLogReads(client, retainedKey))
    const [live, setLive] = useState<{ url: string, logs: LiveJobLog[] } | null>(null)

    useEffect(() => {
        if (!enabled) {
            return
        }

        const signal = resourceSignal()
        if (signal.aborted) return
        const close = subscribeToJobLogs(sseURL, (log) => {
            const received = { ...log, completedReadsAtArrival: readCountAtArrival() }
            setLive((existing) => ({
                url: sseURL,
                logs: mergeLiveLogs(existing?.url === sseURL ? existing.logs : [], [received]),
            }))
        })
        const retire = () => {
            close()
            setLive(null)
        }
        signal.addEventListener("abort", retire, { once: true })
        return () => {
            signal.removeEventListener("abort", retire)
            close()
        }
    }, [sseURL, enabled, resourceSignal])

    return enabled && live?.url === sseURL ? live.logs : []
}

function useLogDownload(
    scope: WorkflowScope,
    jobId: string,
    searchQuery: string,
    streamFilter: string,
    searchParams: string,
) {
    const download = useMutation({
        mutationFn: async ({ filename, format, scope, jobId, searchQuery, streamFilter, searchParams }: DownloadLogsOptions & {
            scope: WorkflowScope
            jobId: string
            searchQuery: string
            streamFilter: string
            searchParams: string
        }) => {
            scope.requireCurrent()
            const account = accountView().account
            const url = apiEndpoints.workflows.jobs.rawLogs(scope.id, jobId)
            const response = await fetchApi(withQuery(url, searchParams), "failed to download logs", {
                signal: scope.signal(),
            })
            const blob = await readLogDownload(response, {
                format,
                id: jobId,
                workflow_id: scope.id,
                filters: { q: searchQuery, stream: streamFilter || "all" },
            }, logDownloadLimitBytes)
            scope.requireCurrent()
            await saveForAccount(account, () => {
                scope.requireCurrent()
                saveLogDownload(blob, getDownloadFilename(filename, format))
            })
        },
        onSuccess: (_, { scope }) => {
            if (scope.isCurrent()) toast.success("Logs downloaded successfully")
        },
        onError: (error, { scope }) => {
            if (scope.isCurrent()) toast.error(error.message)
        },
    })

    return {
        isPending: download.isPending,
        mutate: (options: DownloadLogsOptions, callbacks?: { onSuccess?: () => void }) => {
            if (!scope.isCurrent()) return
            download.mutate({ ...options, scope, jobId, searchQuery, streamFilter, searchParams }, {
                onSuccess: () => { if (scope.isCurrent()) callbacks?.onSuccess?.() },
            })
        },
    }
}

function saveLogDownload(blob: Blob, filename: string) {
    const link = document.createElement("a")
    const url = URL.createObjectURL(blob)
    try {
        link.href = url
        link.download = filename
        document.body.appendChild(link)
        link.click()
    } finally {
        link.remove()
        URL.revokeObjectURL(url)
    }
}

function useLogFilters() {
    const pathname = usePathname()
    const router = useRouter()
    const searchParams = useSearchParams()

    const searchQuery = searchParams.get("q") || ""
    const streamFilter = searchParams.get("stream") || ""

    const updateFilter = (name: string, value: string) => {
        const params = new URLSearchParams(searchParams.toString())
        if (value) {
            params.set(name, value)
        } else {
            params.delete(name)
        }
        router.push(buildLogViewerUrl(pathname, params.toString(), ""))
    }

    const params = new URLSearchParams()
    if (searchQuery) params.set("q", searchQuery)
    if (streamFilter) params.set("stream", streamFilter)

    return {
        searchQuery,
        streamFilter,
        updateSearchQuery: (value: string) => updateFilter("q", value),
        applyStreamFilter: (value: string) => updateFilter("stream", value),
        getSearchQueryParams: params.toString(),
    }
}

function subscribeToJobLogs(sseURL: string, append: (_log: JobLog) => void) {
    let closed = false
    const account = accountView().account
    requireAccount(account)
    const eventSource = new EventSource(sseURL, {
        withCredentials: true,
    })

    const handleLog = (event: MessageEvent<string>) => {
        if (closed || !accountIsCurrent(account)) return
        try {
            const logData = normalizeJobLog(JSON.parse(event.data) as JobLogWire)

            append(logData)
        } catch {
            /* ignore parsing errors */
        }
    }

    const handleError = () => {
        if (!closed && accountIsCurrent(account)) toast.error("Log streaming error occurred")
    }

    eventSource.addEventListener("log", handleLog)
    eventSource.addEventListener("error", handleError)

    eventSource.onerror = () => {
        // Silent on normal disconnects.
        if (!closed && accountIsCurrent(account) && eventSource.readyState !== EventSource.CLOSED) {
            toast.error("Lost connection to log stream")
        }
    }

    function close() {
        if (closed) return
        closed = true
        account?.signal.removeEventListener("abort", close)
        eventSource.onerror = null
        eventSource.removeEventListener("log", handleLog)
        eventSource.removeEventListener("error", handleError)
        eventSource.close()
    }
    account?.signal.addEventListener("abort", close, { once: true })
    return close
}

function fetchLogPage(url: string, pageParam: unknown, signal: AbortSignal, search = "") {
    const params = new URLSearchParams(search)
    if (pageParam) params.set("cursor", String(pageParam))
    return fetchApiJson<JobLogsResponse>(
        withQuery(url, params),
        "failed to fetch job logs",
        { signal },
    )
}

function retainedLogPage(res: JobLogsResponse): JobLogsResponse {
    return {
        id: res.id,
        workflow_id: res.workflow_id,
        logs: (res.logs || []).map((log) => normalizeJobLog(log)),
        cursor: res.cursor || undefined,
    }
}

function searchedLogPage(res: JobLogsResponse, workflowId: string, jobId: string): JobLogsResponse {
    return {
        id: jobId,
        workflow_id: workflowId,
        logs: (res.logs || []).map((log) => normalizeJobLog(log, res.highlight_token)),
        cursor: res.cursor || undefined,
        highlight_token: res.highlight_token,
    }
}
