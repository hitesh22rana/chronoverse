"use client"

import {
    useCallback,
    useEffect,
    useEffectEvent,
    useLayoutEffect,
    useRef,
    useState,
    useTransition,
} from "react"
import type {
    MouseEvent as ReactMouseEvent,
    PointerEvent as ReactPointerEvent,
} from "react"
import {
    usePathname,
    useRouter,
    useSearchParams,
} from "next/navigation"
import { Download, Filter, Loader2, RefreshCw, Search } from "lucide-react"
import { toast } from "sonner"
import { Virtuoso } from "react-virtuoso"
import type { ListRange, VirtuosoHandle } from "react-virtuoso"

import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Switch } from "@/components/ui/switch"
import {
    Card,
    CardContent,
    CardHeader,
    CardTitle,
} from "@/components/ui/card"
import {
    Popover,
    PopoverTrigger,
    PopoverContent,
} from "@/components/ui/popover"
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group"
import { Label } from "@/components/ui/label"
import { Separator } from "@/components/ui/separator"
import { accountIsCurrent, accountView } from "@/features/auth/account-coordination"
import { logsFromPages, mergeLiveLogs } from "@/features/logs/log-data"
import { useJobLogs } from "@/features/logs/use-job-logs"
import { LogRow } from "@/features/logs/log-row"
import { parseLogMessage } from "@/features/logs/log-message"
import type { DownloadLogsFormat, JobLog, LiveJobLog } from "@/features/logs/types"

import { cn } from "@/lib/utils"
import {
    buildLogViewerUrl,
    formatLogLineSelection,
    getNextLogLineSelection,
    getSelectedLogText,
    getUnavailableSelectionMessage,
    parseLogLineSelection,
    shouldFetchMoreLogsForSelection,
    shouldIgnoreLogRowSelection,
} from "@/features/logs/log-line-selection"
import type { LogLineSelection } from "@/features/logs/log-line-selection"

interface LogViewerProps {
    workflowId: string
    jobId: string
    jobStatus: string
    completedAt: string
}

function useLogSearchInteractions(model: any) {
    const {
        searchInput,
        searchQuery,
        pendingSearchQueryRef,
        startSearchTransition,
        updateSearchQuery,
        searchInputRef,
        setIsSearchFocused,
        isSearchFocused,
    } = model

    useEffect(() => {
        const timer = setTimeout(() => {
            if (searchInput !== searchQuery) {
                pendingSearchQueryRef.current = searchInput
                startSearchTransition(() => updateSearchQuery(searchInput))
            }
        }, 500)

        return () => clearTimeout(timer)
    }, [
        pendingSearchQueryRef,
        searchInput,
        searchQuery,
        startSearchTransition,
        updateSearchQuery,
    ])

    useEffect(() => {
        const handleKeyDown = (event: KeyboardEvent) => {
            if ((event.ctrlKey || event.metaKey) && event.key === "f") {
                event.preventDefault()
                searchInputRef.current?.focus()
                setIsSearchFocused(true)
            }

            if (event.key === "Escape" && isSearchFocused) {
                setIsSearchFocused(false)
                searchInputRef.current?.blur()
            }
        }

        window.addEventListener("keydown", handleKeyDown)
        return () => window.removeEventListener("keydown", handleKeyDown)
    }, [isSearchFocused, searchInputRef, setIsSearchFocused])
}


function useLogViewerActions(model: any) {
    const {
        searchParams,
        router,
        pathname,
        setLineSelection,
        lineSelection,
        selectionAnchorRef,
        rowPointerGestureRef,
        logs,
    } = model

    const updateJsonRendering = (enabled: boolean) => {
        const params = new URLSearchParams(searchParams.toString())

        if (enabled) {
            params.set("json", "true")
        } else {
            params.delete("json")
        }

        const query = params.toString()
        const hash = window.location.hash
        router.replace(buildLogViewerUrl(pathname, query, hash), { scroll: false })
    }

    const {
        clearLineSelection,
        selectLogLine,
        copyLogLines,
        copyPermalink,
    } = useLogLineSelectionActions({
        lineSelection,
        setLineSelection,
        selectionAnchorRef,
        logs,
    })

    const {
        handleLogRowClick,
        handleLogRowPointerDown,
        handleLogRowPointerMove,
    } = useLogRowGestures({
        rowPointerGestureRef,
        selectLogLine,
    })

    return {
        updateJsonRendering,
        clearLineSelection,
        handleLogRowClick,
        handleLogRowPointerDown,
        handleLogRowPointerMove,
        copyLogLines,
        copyPermalink,
    }
}

function useLogLineSelectionActions(model: any) {
    const account = accountView().account
    const {
        lineSelection,
        setLineSelection,
        selectionAnchorRef,
        logs,
    } = model

    const updateLineSelection = (selection: LogLineSelection) => {
        setLineSelection(selection)

        const url = new URL(window.location.href)
        url.hash = formatLogLineSelection(selection)
        window.history.replaceState(window.history.state, "", url)
    }

    const clearLineSelection = () => {
        if (!lineSelection && !window.location.hash) {
            return
        }

        setLineSelection(null)
        selectionAnchorRef.current = null

        const url = new URL(window.location.href)
        url.hash = ""
        window.history.replaceState(window.history.state, "", url)
    }

    const selectLogLine = (lineNumber: number, extendSelection: boolean) => {
        const anchor = selectionAnchorRef.current
        const anchorLine = typeof anchor === "string" ? logs.findIndex((log: JobLog) => log.event_id === anchor) + 1 : anchor
        const selection = getNextLogLineSelection(lineNumber, anchorLine || lineSelection?.start || null, extendSelection)

        if (!extendSelection) {
            selectionAnchorRef.current = logs[lineNumber - 1].event_id
        }
        updateLineSelection(selection)
    }

    const copyLogLines = async (selection: LogLineSelection) => {
        if (!accountIsCurrent(account)) return
        try {
            const text = getSelectedLogText(logs.map((log: JobLog) => log.message), selection)
            await navigator.clipboard.writeText(text)
            if (accountIsCurrent(account)) toast.success(selection.start === selection.end ? "Log line copied" : "Log lines copied")
        } catch {
            if (accountIsCurrent(account)) toast.error("Failed to copy log lines")
        }
    }

    const copyPermalink = async (selection: LogLineSelection) => {
        if (!accountIsCurrent(account)) return
        try {
            updateLineSelection(selection)

            const url = new URL(window.location.href)
            url.hash = formatLogLineSelection(selection)
            await navigator.clipboard.writeText(url.toString())
            if (accountIsCurrent(account)) toast.success("Log permalink copied")
        } catch {
            if (accountIsCurrent(account)) toast.error("Failed to copy log permalink")
        }
    }

    return {
        clearLineSelection,
        selectLogLine,
        copyLogLines,
        copyPermalink,
    }
}

function useLogRowGestures(model: any) {
    const { rowPointerGestureRef, selectLogLine } = model

    const handleLogRowClick = (
        lineNumber: number,
        event: ReactMouseEvent<HTMLButtonElement>
    ) => {
        const target = event.target
        const isLineOptionsInteraction = target instanceof Element && Boolean(target.closest("[data-line-options]"))
        // Keyboard activation has detail 0 and must ignore a previous pointer drag.
        const wasPointerDrag = event.detail > 0 && Boolean(rowPointerGestureRef.current?.didDrag)
        rowPointerGestureRef.current = null

        if (shouldIgnoreLogRowSelection(wasPointerDrag, isLineOptionsInteraction)) {
            return
        }

        selectLogLine(lineNumber, event.shiftKey)
    }

    const handleLogRowPointerDown = (event: ReactPointerEvent<HTMLButtonElement>) => {
        // The line-options gutter is a sibling of the row button, so its pointer events never reach this handler.
        if (event.shiftKey && event.button === 0) {
            event.preventDefault()
            window.getSelection()?.removeAllRanges()
        }

        rowPointerGestureRef.current = {
            startX: event.clientX,
            startY: event.clientY,
            didDrag: false,
        }
    }

    const handleLogRowPointerMove = (event: ReactPointerEvent<HTMLButtonElement>) => {
        const gesture = rowPointerGestureRef.current
        if (!gesture || gesture.didDrag) {
            return
        }

        const deltaX = event.clientX - gesture.startX
        const deltaY = event.clientY - gesture.startY
        if (Math.hypot(deltaX, deltaY) >= 4) {
            gesture.didDrag = true
        }
    }

    return {
        handleLogRowClick,
        handleLogRowPointerDown,
        handleLogRowPointerMove,
    }
}

export function LogsViewer({
    workflowId,
    jobId,
    jobStatus,
    completedAt,
}: LogViewerProps) {
    const [isSearchPending, startSearchTransition] = useTransition()
    const router = useRouter()
    const pathname = usePathname()
    const searchParams = useSearchParams()

    const [popoverOpen, setPopoverOpen] = useState(false)
    const [downloadPopoverOpen, setDownloadPopoverOpen] = useState(false)
    const [isSearchFocused, setIsSearchFocused] = useState(false)
    const searchInputRef = useRef<HTMLInputElement>(null)
    const rowPointerGestureRef = useRef<{
        startX: number
        startY: number
        didDrag: boolean
    } | null>(null)
    const pendingSearchQueryRef = useRef<string | null>(null)
    const virtuosoRef = useRef<VirtuosoHandle>(null)

    const {
        logs,
        isLoading: isLogsLoading,
        error: logsError,
        fetchNextPage,
        canRefreshLogs,
        refreshLogs,
        searchQuery,
        updateSearchQuery,
        streamFilter,
        applyStreamFilter,
        isFetchingNextPage,
        isLogReadPending,
        isCurrentLogRead,
        hasSuccessfulLogRead,
        liveRead,
        liveLogs,
        readCount,
        hasNextPage,
        downloadLogsMutation,
        isDownloadLogsMutationLoading,
        isRetentionDisabled,
        isLogsUnsupportedForKind,
        workflowKind,
        isWorkflowLoading,
    } = useJobLogs(workflowId, jobId, jobStatus)

    const [searchInput, setSearchInput] = useState(searchQuery)
    const stream = streamFilter || "all"
    const [downloadFilename, setDownloadFilename] = useState(`${jobId}-logs`)
    const [downloadFormat, setDownloadFormat] = useState<DownloadLogsFormat>("txt")
    const disableLogInteractions = isRetentionDisabled || isLogsUnsupportedForKind
    const parseJson = searchParams.get("json") === "true"
    const datasetKey = logDatasetKey(pathname, searchParams)
    const { lineSelection, setLineSelection, selectionAnchorRef, handleRenderedRangeChanged, handleScrollerRef } = useLogSelection({
        workflowId, jobId, jobStatus, datasetKey, logs, isLogsLoading, isWorkflowLoading, logsError,
        isLogReadPending, isCurrentLogRead, hasSuccessfulLogRead, liveRead, liveLogs, readCount,
        hasNextPage, fetchNextPage, virtuosoRef,
    })

    const {
        updateJsonRendering,
        clearLineSelection,
        handleLogRowClick,
        handleLogRowPointerDown,
        handleLogRowPointerMove,
        copyLogLines,
        copyPermalink,
    } = useLogViewerActions({
        searchParams,
        router,
        pathname,
        setLineSelection,
        lineSelection,
        selectionAnchorRef,
        rowPointerGestureRef,
        logs,
    })

    useEffect(() => {
        const pendingSearchQuery = pendingSearchQueryRef.current
        if (pendingSearchQuery !== null) {
            if (searchQuery === pendingSearchQuery) {
                pendingSearchQueryRef.current = null
            }
            return
        }

        setSearchInput(searchQuery)
    }, [searchQuery])


    useLogSearchInteractions({
        searchInput,
        searchQuery,
        pendingSearchQueryRef,
        startSearchTransition,
        updateSearchQuery,
        searchInputRef,
        setIsSearchFocused,
        isSearchFocused,
    })

    const parseLog = (message: string, highlightToken?: string) =>
        parseLogMessage(message, highlightToken, parseJson)

    const renderLogRow = (index: number) => (
        <LogRow
            key={logs[index]?.event_id}
            index={index}
            model={{
                logs,
                lineSelection,
                jobStatus,
                isLogReadPending,
                disableLogInteractions,
                parseLog,
                handleLogRowPointerDown,
                handleLogRowPointerMove,
                rowPointerGestureRef,
                handleLogRowClick,
                copyLogLines,
                copyPermalink,
            }}
        />
    )

    const handleEndReached = () => {
        if (hasNextPage && !isFetchingNextPage) {
            fetchNextPage()
        }
    }

    return <LogsViewerView model={{
        jobStatus,
        logs,
        isLogsLoading,
        isWorkflowLoading,
        isLogReadPending,
        canRefreshLogs,
        refreshLogs,
        logsError,
        isLogsUnsupportedForKind,
        workflowKind,
        isRetentionDisabled,
        searchQuery,
        streamFilter,
        isFetchingNextPage,
        virtuosoRef,
        handleScrollerRef,
        renderLogRow,
        handleEndReached,
        handleRenderedRangeChanged,
        parseJson,
        updateJsonRendering,
        completedAt,
        popoverOpen,
        setPopoverOpen,
        disableLogInteractions,
        searchInputRef,
        searchInput,
        setSearchInput,
        clearLineSelection,
        setIsSearchFocused,
        isSearchPending,
        stream,
        applyStreamFilter,
        startSearchTransition,
        downloadPopoverOpen,
        setDownloadPopoverOpen,
        downloadLogsMutation,
        isDownloadLogsMutationLoading,
        downloadFilename,
        setDownloadFilename,
        downloadFormat,
        setDownloadFormat,
    }} />
}

function LogsViewerView({ model }: { model: any }) {
    const {
        jobStatus,
        logs,
        isFetchingNextPage,
        parseJson,
        updateJsonRendering,
        completedAt,
        popoverOpen,
        setPopoverOpen,
        disableLogInteractions,
        searchInputRef,
        searchInput,
        setSearchInput,
        clearLineSelection,
        setIsSearchFocused,
        isSearchPending,
        stream,
        applyStreamFilter,
        startSearchTransition,
        downloadPopoverOpen,
        setDownloadPopoverOpen,
        downloadLogsMutation,
        isDownloadLogsMutationLoading,
        downloadFilename,
        setDownloadFilename,
        downloadFormat,
        setDownloadFormat,
    } = model

    return (
        <Card className="flex flex-col flex-1 w-full min-h-dvh h-full py-0 pb-6 motion-safe:animate-in motion-safe:fade-in motion-safe:duration-200">
            <CardHeader className="sticky top-0 z-30 bg-card/95 backdrop-blur supports-backdrop-filter:bg-card/60 border-b space-y-4 p-6 rounded-t-2xl">
                <div className="flex items-center justify-between gap-2">
                    <CardTitle>Logs</CardTitle>
                    <Button variant="outline" size="icon" aria-label="Refresh logs"
                        disabled={!model.canRefreshLogs || model.isLogsLoading}
                        onClick={model.refreshLogs}>
                        <RefreshCw className="size-4" />
                    </Button>
                </div>

                <div className="flex lg:flex-row flex-col items-center justify-between gap-4">
                    <div className="relative w-full flex items-center gap-2">
                        <Search className="absolute left-3 top-1/2 transform -translate-y-1/2 h-4 w-4 text-muted-foreground" />
                        <Input
                            ref={searchInputRef}
                            placeholder="Search logs... (Ctrl+F)"
                            value={searchInput}
                            onChange={(e) => {
                                setSearchInput(e.target.value)
                                clearLineSelection()
                            }}
                            onFocus={() => setIsSearchFocused(true)}
                            onBlur={() => setIsSearchFocused(false)}
                            className="pl-10 pr-8 w-full"
                            disabled={disableLogInteractions}
                        />
                        <div className="absolute right-14 flex items-center">
                            {isSearchPending && <Loader2 className="size-4 animate-spin" />}
                        </div>
                        <div className="flex items-center gap-2">
                            <Popover open={popoverOpen} onOpenChange={setPopoverOpen}>
                                <PopoverTrigger asChild>
                                    <Button variant="outline" size="icon" aria-label="Filter logs" disabled={disableLogInteractions}>
                                        <Filter className="size-4" />
                                    </Button>
                                </PopoverTrigger>
                                <PopoverContent className="w-46 m-2 flex flex-col gap-4" align="end">
                                    <div className="flex flex-col gap-2">
                                        <Label className="text-md">Log level</Label>
                                        <Separator />
                                    </div>
                                    <RadioGroup
                                        value={stream}
                                        onValueChange={(value) => {
                                            setPopoverOpen(false)
                                            clearLineSelection()
                                            startSearchTransition(() => {
                                                applyStreamFilter(value === "all" ? "" : value)
                                            })
                                        }}
                                        className="flex flex-col gap-2"
                                    >
                                        <div className="flex items-center gap-2">
                                            <RadioGroupItem value="all" id="stream-all" />
                                            <Label htmlFor="stream-all" className="text-sm font-medium">
                                                All
                                            </Label>
                                        </div>
                                        <div className="flex items-center gap-2">
                                            <RadioGroupItem value="stdout" id="stream-stdout" />
                                            <Label htmlFor="stream-stdout" className="text-sm font-medium">
                                                stdout
                                            </Label>
                                        </div>
                                        <div className="flex items-center gap-2">
                                            <RadioGroupItem value="stderr" id="stream-stderr" />
                                            <Label htmlFor="stream-stderr" className="text-sm font-medium">
                                                stderr
                                            </Label>
                                        </div>
                                    </RadioGroup>
                                </PopoverContent>
                            </Popover>
                        </div>
                    </div>

                    <div className="flex items-center gap-2">
                        <div className="flex items-center gap-2">
                            <span className={cn("text-sm font-medium", { "text-muted-foreground": !parseJson })}>
                                JSON
                            </span>
                            <Switch
                                checked={parseJson}
                                onCheckedChange={updateJsonRendering}
                                disabled={(jobStatus === "CANCELED" && logs.length === 0) || (logs.length === 0 && !!completedAt)}
                            />
                        </div>
                        <Popover open={downloadPopoverOpen} onOpenChange={setDownloadPopoverOpen}>
                            <PopoverTrigger asChild>
                                <Button
                                    variant="outline"
                                    size="sm"
                                    disabled={disableLogInteractions || isDownloadLogsMutationLoading || logs.length === 0 || jobStatus === "RUNNING"}
                                >
                                    {isDownloadLogsMutationLoading ? (
                                        <Loader2 className="h-4 w-4 animate-spin" />
                                    ) : (
                                        <Download className="h-4 w-4" />
                                    )}
                                    Download
                                </Button>
                            </PopoverTrigger>
                            <PopoverContent className="w-64 m-2 flex flex-col gap-4" align="end">
                                <div className="flex flex-col gap-2">
                                    <Label htmlFor="download-filename" className="text-md">File name</Label>
                                    <Input
                                        id="download-filename"
                                        value={downloadFilename}
                                        onChange={(e) => setDownloadFilename(e.target.value)}
                                        disabled={isDownloadLogsMutationLoading}
                                    />
                                </div>
                                <div className="flex flex-col gap-2">
                                    <Label className="text-md">File type</Label>
                                    <Separator />
                                    <RadioGroup
                                        value={downloadFormat}
                                        onValueChange={(value) => setDownloadFormat(value as DownloadLogsFormat)}
                                        className="flex flex-col gap-2"
                                        disabled={isDownloadLogsMutationLoading}
                                    >
                                        <div className="flex items-center gap-2">
                                            <RadioGroupItem value="txt" id="download-format-txt" />
                                            <Label htmlFor="download-format-txt" className="text-sm font-medium">
                                                txt
                                            </Label>
                                        </div>
                                        <div className="flex items-center gap-2">
                                            <RadioGroupItem value="json" id="download-format-json" />
                                            <Label htmlFor="download-format-json" className="text-sm font-medium">
                                                json
                                            </Label>
                                        </div>
                                        <div className="flex items-center gap-2">
                                            <RadioGroupItem value="jsonl" id="download-format-jsonl" />
                                            <Label htmlFor="download-format-jsonl" className="text-sm font-medium">
                                                jsonl
                                            </Label>
                                        </div>
                                    </RadioGroup>
                                </div>
                                <Button
                                    onClick={() => {
                                        downloadLogsMutation.mutate(
                                            { filename: downloadFilename, format: downloadFormat },
                                            { onSuccess: () => setDownloadPopoverOpen(false) }
                                        )
                                    }}
                                    disabled={isDownloadLogsMutationLoading}
                                    className="w-full"
                                >
                                    {isDownloadLogsMutationLoading ? (
                                        <Loader2 className="h-4 w-4 animate-spin" />
                                    ) : (
                                        <Download className="h-4 w-4" />
                                    )}
                                    Download
                                </Button>
                            </PopoverContent>
                        </Popover>
                    </div>
                </div>
            </CardHeader>

            <CardContent className="flex flex-col flex-1 w-full h-full font-mono text-sm md:p-2 p-0">
                <LogResults model={model} />
                {isFetchingNextPage && (
                    <div className="flex items-center justify-center py-4">
                        <Loader2 className="h-4 w-4 animate-spin" />
                        <span className="text-sm text-muted-foreground">Loading older logs...</span>
                    </div>
                )}
            </CardContent>
        </Card>
    )
}

// A Map: jobStatus is server-supplied, and a plain object would resolve
// "constructor" and friends through the prototype chain.
const emptyLogMessages = new Map<string, string>([
    ["RUNNING", "Logs will appear here as the job executes"],
    ["PENDING", "Job is waiting to start"],
    ["QUEUED", "Job is waiting to start"],
    ["FAILED", "Job failed to execute, no logs available"],
    ["COMPLETED", "Job completed successfully, but no logs were produced"],
])

function LogResults({ model }: { model: any }) {
    const { isLogsLoading, jobStatus, isWorkflowLoading, isLogReadPending, canRefreshLogs, logsError, logs, virtuosoRef, handleScrollerRef, renderLogRow, handleEndReached, handleRenderedRangeChanged, isLogsUnsupportedForKind, isRetentionDisabled, workflowKind, searchQuery, streamFilter } = model
    const isWaitingForFirstPage = canRefreshLogs && isLogReadPending && logs.length === 0
    if (isLogsLoading || !jobStatus || isWorkflowLoading || isWaitingForFirstPage) return (
        <div className="flex items-center justify-center h-full m-auto">
            <div className="flex items-center gap-2">
                <Loader2 className="h-6 w-6 animate-spin" />
                <span>Loading logs...</span>
            </div>
        </div>
    )
    if (logsError) return (
        <div className="flex items-center justify-center h-full m-auto">
            <div className="text-center">
                <div className="text-red-500 mb-2">Error loading logs</div>
                <div className="text-sm text-muted-foreground">{logsError.message}</div>
            </div>
        </div>
    )
    if (logs.length > 0) return (
        <Virtuoso
            ref={virtuosoRef}
            scrollerRef={handleScrollerRef}
            totalCount={logs.length}
            itemContent={renderLogRow}
            endReached={handleEndReached}
            rangeChanged={handleRenderedRangeChanged}
            overscan={200}
            className="flex flex-1 w-full h-full"
        />
    )

    let title = "No logs available"
    let description: React.ReactNode = emptyLogMessages.get(jobStatus) ?? "This job did not produce any logs"
    const kind = <span className="dark:text-white text-black font-semibold">{workflowKind?.charAt(0) + workflowKind?.substring(1).toLowerCase()}</span>
    if (isLogsUnsupportedForKind) {
        description = <>Logs are not available for {kind} workflows.</>
    } else if (isRetentionDisabled) {
        description = <>Log retention is disabled for this {kind} workflow</>
    } else if (searchQuery || streamFilter) {
        title = "No logs found"
        description = "Try adjusting your search query or filters"
    }
    return (
        <div className="flex flex-col items-center justify-center h-full text-muted-foreground m-auto">
            <div className="text-lg mb-2">{title}</div>
            <div className="text-sm text-center">{description}</div>
        </div>
    )
}

type LogSelectionModel = Pick<ReturnType<typeof useJobLogs>, "logs" | "isWorkflowLoading" | "isLogReadPending" | "isCurrentLogRead" | "hasSuccessfulLogRead" | "liveRead" | "liveLogs" | "readCount" | "hasNextPage" | "fetchNextPage"> & {
    workflowId: string
    jobId: string
    jobStatus: string
    datasetKey: string
    isLogsLoading: boolean
    logsError: ReturnType<typeof useJobLogs>["error"]
    virtuosoRef: React.RefObject<VirtuosoHandle | null>
}

function boundLogScrollIndex(selection: LogLineSelection | null, requested: LogLineSelection | null) {
    if (!selection || selection.end !== requested?.end) return -1
    return selection.start - 1
}

function useLogSelection({
    workflowId,
    jobId,
    jobStatus,
    datasetKey,
    logs,
    isLogsLoading,
    isWorkflowLoading,
    logsError,
    isLogReadPending,
    isCurrentLogRead,
    hasSuccessfulLogRead,
    liveRead,
    liveLogs,
    readCount,
    hasNextPage,
    fetchNextPage,
    virtuosoRef,
}: LogSelectionModel) {
    const lastScrolledSelectionRef = useRef("")
    const pendingScrollSelectionRef = useRef<{ key: string; index: number; correcting: boolean } | null>(null)
    const lastUnavailableSelectionRef = useRef("")
    const selectionAnchorRef = useRef<number | string | null>(null)
    const canResolveSelection = hasSuccessfulLogRead && !isLogReadPending
    const { lineSelection, resolvedRange, pendingPageSelection, setLineSelection } = useStableLogSelection(
        datasetKey, logs, selectionAnchorRef, `${workflowId}:${jobId}`,
        canResolveSelection, Boolean(hasNextPage), liveRead, liveLogs, readCount,
    )

    const selectionKey = `${jobStatus}:${datasetKey}${resolvedRange ? formatLogLineSelection(resolvedRange) : ""}`
    const scrollIndex = boundLogScrollIndex(lineSelection, resolvedRange)
    const scrollSelectionKey = JSON.stringify([jobStatus, datasetKey, logs[scrollIndex]?.event_id])
    const confirmedSelectionEnd = lineSelection?.end ?? 0
    const fetchSelectionPage = useEffectEvent(() => { void fetchNextPage() })
    const selectionToResolve = resolvedRange ?? pendingPageSelection
    const isSelectionUnavailable = Boolean(
        resolvedRange &&
        canResolveSelection &&
        hasNextPage === false &&
        confirmedSelectionEnd < resolvedRange.end,
    )

    useLayoutEffect(() => () => { pendingScrollSelectionRef.current = null },
        [scrollSelectionKey, scrollIndex, isLogReadPending, readCount])

    const handleScrollerRef = useCallback((scroller: HTMLElement | Window | null) => {
        if (scroller) return
        lastScrolledSelectionRef.current = ""
        pendingScrollSelectionRef.current = null
    }, [])

    const handleRenderedRangeChanged = (range: ListRange) => {
        correctRenderedSelection(range, pendingScrollSelectionRef, lastScrolledSelectionRef, virtuosoRef, isCurrentLogRead)
    }

    useEffect(() => {
        if (isLogReadPending || !selectionToResolve || isLogsLoading || isWorkflowLoading || logsError) {
            return
        }

        if (scrollIndex >= 0) {
            if (lastScrolledSelectionRef.current !== scrollSelectionKey && pendingScrollSelectionRef.current === null) {
                const target = { key: scrollSelectionKey, index: scrollIndex, correcting: false }
                pendingScrollSelectionRef.current = target
                requestAnimationFrame(() => {
                    if (pendingScrollSelectionRef.current !== target || !isCurrentLogRead()) return
                    lastScrolledSelectionRef.current = ""
                    virtuosoRef.current?.scrollToIndex({
                        index: target.index,
                        align: "start",
                    })
                })
            }
            return
        }

        if (shouldFetchMoreLogsForSelection(selectionToResolve, confirmedSelectionEnd, Boolean(hasNextPage))) {
            fetchSelectionPage()
        }
    }, [
        hasNextPage,
        isLogReadPending,
        isLogsLoading,
        isWorkflowLoading,
        selectionToResolve,
        logs.length,
        confirmedSelectionEnd,
        logsError,
        readCount,
        isCurrentLogRead,
        scrollSelectionKey,
        scrollIndex,
        virtuosoRef,
    ])

    useEffect(() => {
        if (!isSelectionUnavailable || !resolvedRange) {
            return
        }

        if (lastUnavailableSelectionRef.current === selectionKey) {
            return
        }

        lastUnavailableSelectionRef.current = selectionKey
        toast.warning(getUnavailableSelectionMessage(resolvedRange))
    }, [isSelectionUnavailable, resolvedRange, selectionKey])

    return { lineSelection, setLineSelection, selectionAnchorRef, handleRenderedRangeChanged, handleScrollerRef }
}

type SelectedLogRows = {
    range: LogLineSelection
    dataset: string
    eventIds: string[] | null
    liveRead: ReturnType<typeof useJobLogs>["liveRead"]
    readCount: number
}

type LogFragmentChange = Pick<SelectedLogRows, "range" | "dataset"> & { nextRange: LogLineSelection | null }

function logDatasetKey(pathname: string, filters: Pick<URLSearchParams, "get">) {
    return JSON.stringify([pathname, filters.get("q") || "", filters.get("stream") || ""])
}

function logSelectionMismatch(logs: JobLog[], start: number, eventIds: string[]) {
    return eventIds.findIndex((id, offset) => logs[start + offset]?.event_id !== id)
}

function moveLiveLogSelection(logs: JobLog[], current: SelectedLogRows, eventIds: string[], liveRead: SelectedLogRows["liveRead"]) {
    const start = logs.findIndex((log) => log.event_id === eventIds[0])
    // A line fragment can only represent a contiguous range of the original events.
    if (logSelectionMismatch(logs, start, eventIds) !== -1) return "changed" as const
    const offset = start + 1 - current.range.start
    return {
        ...current,
        range: { start: start + 1, end: Math.min(current.range.end + offset, Number.MAX_SAFE_INTEGER) },
        liveRead,
    }
}

function isLiveReadUnchanged(previous: SelectedLogRows["liveRead"], next: SelectedLogRows["liveRead"]) {
    if (next === null) return false
    if (next === previous) return true
    // TanStack Query preserves unchanged page objects when older pagination appends.
    return Boolean(previous && next && previous.length < next.length &&
        previous.every((page, index) => page === next[index]))
}

function compareSelectedLogEvents(
    logs: JobLog[],
    current: SelectedLogRows,
    hasNextPage: boolean,
    canResolveSelection: boolean,
    liveRead: SelectedLogRows["liveRead"],
    liveLogs: LiveJobLog[],
    readCount: SelectedLogRows["readCount"],
) {
    const { range, eventIds } = current
    if (!eventIds) {
        if (!canResolveSelection) return "matched"
        const confirmed = selectedEventIds(logs.slice(range.start - 1, range.end), readCount, null)
        return hasNextPage && confirmed.length < range.end - range.start + 1 ? "pending" : "snapshot"
    }
    const sameLiveRead = isLiveReadUnchanged(current.liveRead, liveRead)
    const startIndex = range.start - 1
    let logsAtRead = logs
    let startAtRead = startIndex
    if (!sameLiveRead && liveRead && current.liveRead) {
        // Compare both retained snapshots with the same live arrivals, even when React batches them.
        const liveBeforeRead = liveLogs.filter((log) => log.completedReadsAtArrival < readCount)
        const previous = mergeLiveLogs(logsFromPages(current.liveRead), liveBeforeRead)
        startAtRead = previous.findIndex((log) => log.event_id === eventIds[0])
        if (logSelectionMismatch(previous, startAtRead, eventIds) !== -1) return "changed"
        logsAtRead = mergeLiveLogs(logsFromPages(liveRead), liveBeforeRead)
    }
    const mismatch = logSelectionMismatch(logsAtRead, startAtRead, eventIds)
    if (mismatch !== -1) {
        if (sameLiveRead && logsAtRead[startAtRead + mismatch]) {
            return moveLiveLogSelection(logs, current, eventIds, liveRead)
        }
        if (!canResolveSelection) return "waiting"
        return !logsAtRead[startAtRead + mismatch] && hasNextPage ? "pending" : "changed"
    }
    if (logsAtRead !== logs && logSelectionMismatch(logs, startIndex, eventIds) !== -1) {
        return moveLiveLogSelection(logs, current, eventIds, liveRead)
    }
    if (canResolveSelection &&
        (current.readCount !== readCount || current.liveRead !== liveRead ||
            (!sameLiveRead && startIndex + eventIds.length < Math.min(range.end, logs.length)))) {
        return "snapshot"
    }
    return "matched"
}

function selectedEventIds(rows: JobLog[], readCount: number, boundIds: string[] | null | undefined) {
    const boundCount = boundIds === undefined ? rows.length : boundIds?.length ?? 0
    // Keep the bound prefix and stop before rows received after the read.
    const unconfirmed = rows.findIndex((log, index) =>
        index >= boundCount && (log.completedReadsAtArrival ?? -1) >= readCount,
    )
    return rows.slice(0, unconfirmed === -1 ? rows.length : unconfirmed).map((log) => log.event_id)
}

function visibleLogSelection(range: LogLineSelection | null, eventIds: string[] | null | undefined) {
    if (!range || !eventIds?.length) return null
    return { start: range.start, end: range.start + eventIds.length - 1 }
}

function useStableLogSelection(
    dataset: string,
    logs: JobLog[],
    selectionAnchorRef: React.RefObject<number | string | null>,
    logIdentity: string,
    canResolveSelection: boolean,
    hasNextPage: boolean,
    liveRead: SelectedLogRows["liveRead"],
    liveLogs: LiveJobLog[],
    readCount: SelectedLogRows["readCount"],
) {
    const account = accountView().account
    const [selected, setSelected] = useState<SelectedLogRows | null>(null)
    const [fragmentChange, setFragmentChange] = useState<LogFragmentChange | null>(null)
    const current = selected?.dataset === dataset ? selected : null
    let resolvedRange = current?.eventIds ? current.range : null
    let pendingPageSelection: LogLineSelection | null = null

    function snapshot(range: LogLineSelection, boundIds?: string[] | null): SelectedLogRows {
        const eventIds = selectedEventIds(logs.slice(range.start - 1, range.end), readCount, boundIds)
        return { range, dataset, eventIds, liveRead, readCount }
    }

    const selectFromFragment = useEffectEvent(() => {
        const url = new URL(window.location.href)
        const range = parseLogLineSelection(url.hash)
        // History can move before Next commits the destination URL.
        setSelected(range && {
            range,
            dataset: logDatasetKey(url.pathname, url.searchParams),
            eventIds: null,
            liveRead,
            readCount,
        })
        selectionAnchorRef.current = range?.start ?? null
    })

    useEffect(() => {
        const sync = () => selectFromFragment()
        sync()
        window.addEventListener("hashchange", sync)
        window.addEventListener("popstate", sync)
        return () => {
            window.removeEventListener("hashchange", sync)
            window.removeEventListener("popstate", sync)
        }
    }, [logIdentity])

    if (current) {
        const { range } = current
        const comparison = compareSelectedLogEvents(logs, current, hasNextPage, canResolveSelection, liveRead, liveLogs, readCount)
        if (typeof comparison === "object") {
            setSelected(comparison)
            setFragmentChange({ range, dataset, nextRange: comparison.range })
        } else if (comparison === "snapshot") {
            setSelected(snapshot(range, current.eventIds))
        } else if (comparison !== "matched") {
            resolvedRange = null
            if (comparison === "pending") {
                pendingPageSelection = range
            } else if (comparison === "changed") {
                setSelected(null)
                setFragmentChange({ range, dataset, nextRange: null })
            }
        }
    }

    useLayoutEffect(() => {
        const anchor = selectionAnchorRef.current
        if (typeof anchor !== "number" || !current) return
        selectionAnchorRef.current = current.eventIds?.[anchor - current.range.start] ?? anchor
    }, [current, selectionAnchorRef])

    useLayoutEffect(() => {
        if (!fragmentChange || !accountIsCurrent(account)) return
        if (!fragmentChange.nextRange) selectionAnchorRef.current = null
        updateSelectionFragment(fragmentChange)
    }, [account, selectionAnchorRef, fragmentChange])

    return {
        lineSelection: visibleLogSelection(resolvedRange, current?.eventIds),
        resolvedRange,
        pendingPageSelection,
        setLineSelection: (range: LogLineSelection | null) => setSelected(range ? snapshot(range) : null),
    }
}

function updateSelectionFragment({ range, dataset, nextRange }: LogFragmentChange) {
    const url = new URL(window.location.href)
    if (logDatasetKey(url.pathname, url.searchParams) !== dataset) return

    const selection = parseLogLineSelection(url.hash)
    if (selection?.start === range.start && selection.end === range.end) {
        url.hash = nextRange ? formatLogLineSelection(nextRange) : ""
        window.history.replaceState(window.history.state, "", url)
    }
}

function correctRenderedSelection(
    range: ListRange,
    pendingScrollSelectionRef: React.RefObject<{ key: string; index: number; correcting: boolean } | null>,
    lastScrolledSelectionRef: React.RefObject<string>,
    virtuosoRef: React.RefObject<VirtuosoHandle | null>,
    isCurrentLogRead: () => boolean,
) {
    const pendingScroll = pendingScrollSelectionRef.current
    if (
        !pendingScroll ||
        pendingScroll.correcting ||
        pendingScroll.index < range.startIndex ||
        pendingScroll.index > range.endIndex
    ) {
        return
    }

    pendingScroll.correcting = true
    requestAnimationFrame(() => {
        if (pendingScrollSelectionRef.current !== pendingScroll || !isCurrentLogRead()) {
            return
        }

        virtuosoRef.current?.scrollIntoView({
            index: pendingScroll.index,
            align: "start",
            calculateViewLocation: ({ locationParams }) => ({
                ...locationParams,
                align: "start",
            }),
            done: () => {
                if (pendingScrollSelectionRef.current !== pendingScroll || !isCurrentLogRead()) {
                    return
                }

                pendingScrollSelectionRef.current = null
                lastScrolledSelectionRef.current = pendingScroll.key
            },
        })
    })
}
