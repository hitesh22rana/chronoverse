"use client"

import {
    useEffect,
    useRef,
    useState,
    useTransition,
} from "react"
import {
    Search,
    Filter,
    RefreshCw,
    ChevronLeft,
    ChevronRight,
    X,
    Loader2,
} from "lucide-react"

import gsap from "gsap"
import { useGSAP } from "@gsap/react"

import { Input } from "@/components/ui/input"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import {
    Select,
    SelectContent,
    SelectItem,
    SelectTrigger,
    SelectValue,
} from "@/components/ui/select"
import {
    Popover,
    PopoverContent,
    PopoverTrigger,
} from "@/components/ui/popover"
import { Label } from "@/components/ui/label"
import { Separator } from "@/components/ui/separator"

import { EmptyState } from "@/components/empty-state"
import { WorkflowCard, WorkflowCardSkeleton } from "@/features/workflows/workflow-card"

import {
    isDisallowedIntervalKey,
    isIntervalRangeInvalid,
    maximumWorkflowIntervalMinutes,
    minimumWorkflowIntervalMinutes,
    normalizeIntervalFilter,
} from "@/features/workflows/interval-filter"

import { useWorkflows } from "@/features/workflows/use-workflows"
import type { Workflow } from "@/features/workflows/types"

import { cn } from "@/lib/utils"
import { prefersReducedMotion } from "@/lib/motion"

gsap.registerPlugin(useGSAP)

/** Debounce search typing. */
const searchDebounceDelay = 500

/** Release an unacknowledged search so it is requested again. */
const searchRecoveryDelay = 5_000

type SearchDraft = {
    /** Query last observed in the address. */
    query: string
    /** Text in the search box, which can be newer than the query. */
    value: string
    /** Search navigation pushed and not yet seen in the address. */
    pending: { query: string; address: string; released: boolean } | null
}

/** Abandon superseded pushes; preserve newer typing on our acknowledgements. */
function reconcileSearchDraft(draft: SearchDraft, searchQuery: string, navigationKey: string): SearchDraft {
    const acknowledged = draft.pending !== null && draft.pending.query === searchQuery
    const pendingLost =
        draft.pending !== null && navigationKey !== draft.pending.address && searchQuery !== draft.pending.query
    // Settle acknowledgements even when the query is unchanged.
    if (draft.query === searchQuery && !pendingLost && !acknowledged) return draft

    const value = draft.query === searchQuery || acknowledged ? draft.value : searchQuery
    return { query: searchQuery, value, pending: null }
}

export function Workflows() {
    return renderWorkflowsView(useWorkflowsModel())
}

function useWorkflowsModel() {
    const [isSearchPending, startSearchTransition] = useTransition()
    const [isFilterPending, startFilterTransition] = useTransition()
    const [isFiltersOpen, setIsFiltersOpen] = useState(false)
    const [isSearchFocused, setIsSearchFocused] = useState(false)

    // Pending filter inputs; applied on Apply.
    const [filterState, setFilterState] = useState({
        status: "",
        kind: "",
        intervalMin: "",
        intervalMax: "",
    })

    const {
        workflows,
        isLoading,
        searchQuery,
        navigationKey,
        statusFilter,
        kindFilter,
        intervalMin,
        intervalMax,
        updateSearchQuery,
        applyAllFilters,
        clearAllFilters,
        pagination,
        refetch,
        refetchLoading,
    } = useWorkflows({ poll: true })

    const [searchDraft, setSearchDraft] = useState<SearchDraft>({
        query: searchQuery,
        value: searchQuery,
        pending: null,
    })
    // Keep newer typing when our earlier URL update arrives.
    const settledDraft = reconcileSearchDraft(searchDraft, searchQuery, navigationKey)
    if (settledDraft !== searchDraft) {
        setSearchDraft(settledDraft)
    }
    const searchInput = settledDraft.value
    const setSearchInput = (value: string) => setSearchDraft(draft => ({ ...draft, query: searchQuery, value }))
    const clearSearch = () => {
        // Track clearing as pending to prevent a duplicate debounce push.
        setSearchDraft(draft => ({
            ...draft,
            value: "",
            pending: { query: "", address: navigationKey, released: false },
        }))
        updateSearchQuery("")
    }

    useEffect(() => {
        const timer = setTimeout(() => {
            if (searchInput !== searchQuery && (searchDraft.pending === null || searchDraft.pending.released)) {
                setSearchDraft(draft => ({ ...draft, pending: { query: searchInput, address: navigationKey, released: false } }))
                startSearchTransition(() => {
                    updateSearchQuery(searchInput)
                })
            }
        }, searchDebounceDelay)

        return () => clearTimeout(timer)
    }, [searchInput, searchQuery, searchDraft.pending, navigationKey, updateSearchQuery])

    useEffect(() => {
        const pending = searchDraft.pending
        if (pending === null || pending.released) return
        // Retry dropped pushes; retain their identity for delayed acknowledgements.
        const timer = setTimeout(() => {
            setSearchDraft(draft => ({ ...draft, pending: { ...pending, released: true } }))
        }, searchRecoveryDelay)

        return () => clearTimeout(timer)
    }, [searchDraft.pending])

    useEffect(() => {
        const handleKeyDown = (e: KeyboardEvent) => {
            if ((e.ctrlKey || e.metaKey) && e.key === "f") {
                e.preventDefault()
                document.querySelector<HTMLInputElement>("#workflow-search")?.focus()
                setIsSearchFocused(true)
            }

            if (e.key === "Escape" && isSearchFocused) {
                setIsSearchFocused(false)
                document.querySelector<HTMLInputElement>("#workflow-search")?.blur()
            }
        }

        window.addEventListener("keydown", handleKeyDown)
        return () => window.removeEventListener("keydown", handleKeyDown)
    }, [isSearchFocused])

    const handleApplyFilters = () => {
        startFilterTransition(() => {
            applyAllFilters(filterState)
            setIsFiltersOpen(false)
        })
    }

    const handleFiltersOpenChange = (nextOpen: boolean) => {
        if (nextOpen) {
            setFilterState({
                status: statusFilter || "",
                kind: kindFilter || "",
                intervalMin: intervalMin || "",
                intervalMax: intervalMax || "",
            })
        }
        setIsFiltersOpen(nextOpen)
    }

    const handleClearFilters = () => {
        startFilterTransition(() => {
            clearAllFilters()
            setFilterState({
                status: "",
                kind: "",
                intervalMin: "",
                intervalMax: "",
            })
            setIsFiltersOpen(false)
        })
    }

    const activeFiltersCount = [statusFilter, kindFilter, intervalMin, intervalMax].filter(Boolean).length

    const isRangeInvalid = isIntervalRangeInvalid(filterState.intervalMin, filterState.intervalMax)

    const updateIntervalFilter = (field: "intervalMin" | "intervalMax", value: string) => {
        if (value === "") {
            setFilterState((previous) => ({ ...previous, [field]: "" }))
            return
        }

        const normalizedValue = normalizeIntervalFilter(value)
        if (normalizedValue) {
            setFilterState((previous) => ({ ...previous, [field]: normalizedValue }))
        }
    }

    return {
        searchInput,
        setSearchInput,
        setIsSearchFocused,
        isSearchPending,
        isFilterPending,
        activeFiltersCount,
        clearSearch,
        isFiltersOpen,
        handleFiltersOpenChange,
        filterState,
        setFilterState,
        handleClearFilters,
        isRangeInvalid,
        updateIntervalFilter,
        handleApplyFilters,
        refetch,
        isLoading,
        refetchLoading,
        pagination,
        workflows,
        searchQuery,
    }
}

function renderWorkflowsView(model: ReturnType<typeof useWorkflowsModel>) {


    return (
        <div className="mt-8 flex min-h-0 w-full flex-1 flex-col">
            {renderWorkflowListControls(model)}

            {renderWorkflowListResults(model)}
        </div>
    )
}


function renderWorkflowListControls(model: Parameters<typeof renderWorkflowsView>[0]) {
    const {
        searchInput,
        setSearchInput,
        setIsSearchFocused,
        isSearchPending,
        isFilterPending,
        activeFiltersCount,
        clearSearch,
        isFiltersOpen,
        handleFiltersOpenChange,
        filterState,
        setFilterState,
        handleClearFilters,
        isRangeInvalid,
        updateIntervalFilter,
        handleApplyFilters,
        refetch,
        isLoading,
        refetchLoading,
        pagination,
    } = model
    return (
        <div className="space-y-4 mb-4">
            <div className="flex flex-row h-full w-full items-center justify-between gap-4">
                <div className="relative flex w-full">
                    <Search className="absolute left-2.5 top-2.5 size-4 text-muted-foreground" />
                    <Input
                        id="workflow-search"
                        placeholder="Search workflows...(Ctrl+F)"
                        value={searchInput}
                        onChange={(e) => setSearchInput(e.target.value)}
                        onFocus={() => setIsSearchFocused(true)}
                        onBlur={() => setIsSearchFocused(false)}
                        // Reserve space for both the spinner and clear button.
                        className="w-full pl-9 pr-14 h-9"
                    />
                    {isSearchPending && (
                        <Loader2
                            className="absolute right-8 top-2.5 size-4 animate-spin text-muted-foreground"
                            role="progressbar"
                            aria-label="spinner"
                        />
                    )}
                    {searchInput && (
                        <button
                            type="button"
                            className="absolute right-2.5 top-2.5 size-4 cursor-pointer text-muted-foreground hover:text-foreground"
                            onClick={clearSearch}
                            aria-label="Clear search"
                        >
                            <X className="size-4" aria-hidden="true" />
                        </button>
                    )}
                </div>

                <div className="flex items-center gap-2 justify-end">
                    <Popover open={isFiltersOpen} onOpenChange={handleFiltersOpenChange}>
                        <PopoverTrigger asChild>
                            <Button variant="outline" className="relative h-9">
                                {isFilterPending ? (
                                    <Loader2 className="size-3 animate-spin" aria-hidden="true" />
                                ) : (
                                    <Filter className="size-3" aria-hidden="true" />
                                )}
                                <span className="sm:not-sr-only sr-only">Filters</span>
                                {activeFiltersCount > 0 && (
                                    <Badge
                                        variant="secondary"
                                        className="absolute -right-1 -top-1.5 size-4 rounded-full p-0 flex items-center justify-center text-xs overflow-visible"
                                    >
                                        {activeFiltersCount}
                                    </Badge>
                                )}
                            </Button>
                        </PopoverTrigger>
                        <PopoverContent className="max-w-xs w-full m-2" align="center">
                            <div className="space-y-4">
                                <div className="flex items-center justify-between">
                                    <h4 className="font-medium">Filter by</h4>
                                    {activeFiltersCount > 0 && (
                                        <Button
                                            variant="ghost"
                                            size="sm"
                                            onClick={handleClearFilters}
                                            className="h-8 text-muted-foreground hover:text-foreground"
                                        >
                                            <X className="size-3 mr-1" />
                                            Clear all
                                        </Button>
                                    )}
                                </div>

                                <Separator />

                                <div className="flex flex-row w-full gap-2">
                                    <div className="flex flex-col w-full gap-2">
                                        <Label>Status</Label>
                                        <Select
                                            value={filterState.status || "ALL"}
                                            onValueChange={(value) =>
                                                setFilterState(
                                                    (prev: {
                                                        status: string
                                                        kind: string
                                                        intervalMin: string
                                                        intervalMax: string
                                                    }) => ({ ...prev, status: value === "ALL" ? "" : value }),
                                                )
                                            }
                                        >
                                            <SelectTrigger className="w-full">
                                                <SelectValue placeholder="All statuses" />
                                            </SelectTrigger>
                                            <SelectContent>
                                                <SelectItem value="ALL">All statuses</SelectItem>
                                                <SelectItem value="QUEUED">Queued</SelectItem>
                                                <SelectItem value="STARTED">Building</SelectItem>
                                                <SelectItem value="COMPLETED">Active</SelectItem>
                                                <SelectItem value="FAILED">Failed</SelectItem>
                                                <SelectItem value="CANCELED">Canceled</SelectItem>
                                                <SelectItem value="TERMINATED">Terminated</SelectItem>
                                            </SelectContent>
                                        </Select>
                                    </div>

                                    <div className="flex flex-col w-full gap-2">
                                        <Label>Kind</Label>
                                        <Select
                                            value={filterState.kind || "ALL"}
                                            onValueChange={(value) =>
                                                setFilterState(
                                                    (prev: {
                                                        status: string
                                                        kind: string
                                                        intervalMin: string
                                                        intervalMax: string
                                                    }) => ({ ...prev, kind: value === "ALL" ? "" : value }),
                                                )
                                            }
                                        >
                                            <SelectTrigger className="w-full">
                                                <SelectValue placeholder="All kinds" />
                                            </SelectTrigger>
                                            <SelectContent>
                                                <SelectItem value="ALL">All kinds</SelectItem>
                                                <SelectItem value="HEARTBEAT">Heartbeat</SelectItem>
                                                <SelectItem value="CONTAINER">Container</SelectItem>
                                            </SelectContent>
                                        </Select>
                                    </div>
                                </div>

                                <Separator />

                                <div className="flex flex-col gap-2">
                                    <Label htmlFor="workflow-interval-min">Interval Range (minutes)</Label>
                                    <div className="grid grid-cols-2 gap-2">
                                        <div>
                                            <Input
                                                id="workflow-interval-min"
                                                type="number"
                                                inputMode="numeric"
                                                placeholder="Min"
                                                value={filterState.intervalMin}
                                                min={minimumWorkflowIntervalMinutes}
                                                max={maximumWorkflowIntervalMinutes}
                                                step={1}
                                                onKeyDown={(event) => {
                                                    if (isDisallowedIntervalKey(event.key))
                                                        event.preventDefault()
                                                }}
                                                onChange={(event) =>
                                                    updateIntervalFilter("intervalMin", event.target.value)
                                                }
                                                aria-invalid={isRangeInvalid}
                                                aria-describedby={
                                                    isRangeInvalid ? "workflow-interval-error" : undefined
                                                }
                                            />
                                        </div>
                                        <div>
                                            <Input
                                                id="workflow-interval-max"
                                                type="number"
                                                inputMode="numeric"
                                                placeholder="Max"
                                                value={filterState.intervalMax}
                                                min={minimumWorkflowIntervalMinutes}
                                                max={maximumWorkflowIntervalMinutes}
                                                step={1}
                                                onKeyDown={(event) => {
                                                    if (isDisallowedIntervalKey(event.key))
                                                        event.preventDefault()
                                                }}
                                                onChange={(event) =>
                                                    updateIntervalFilter("intervalMax", event.target.value)
                                                }
                                                aria-invalid={isRangeInvalid}
                                                aria-describedby={
                                                    isRangeInvalid ? "workflow-interval-error" : undefined
                                                }
                                            />
                                        </div>
                                    </div>
                                    {isRangeInvalid && (
                                        <p
                                            id="workflow-interval-error"
                                            className="text-xs text-destructive"
                                            role="alert"
                                        >
                                            Maximum must be greater than or equal to minimum.
                                        </p>
                                    )}
                                </div>

                                <Separator />

                                <Button
                                    onClick={handleApplyFilters}
                                    className="w-full"
                                    disabled={isRangeInvalid}
                                >
                                    Apply Filters
                                </Button>
                            </div>
                        </PopoverContent>
                    </Popover>

                    <Button
                        variant="outline"
                        size="icon"
                        onClick={() => refetch()}
                        disabled={isLoading || refetchLoading}
                        className={cn("h-9 w-9", (isLoading || refetchLoading) && "cursor-not-allowed")}
                    >
                        <RefreshCw
                            className={cn("size-4", (isLoading || refetchLoading) && "animate-spin")}
                        />
                        <span className="sr-only">Refresh</span>
                    </Button>

                    <div className="flex items-center gap-1">
                        <Button
                            variant="outline"
                            size="icon"
                            onClick={() => pagination.goToPreviousPage()}
                            disabled={!pagination.hasPreviousPage}
                            className="h-9 w-9"
                        >
                            <ChevronLeft className="size-4" />
                            <span className="sr-only">Previous page</span>
                        </Button>
                        <Button
                            variant="outline"
                            size="icon"
                            onClick={() => pagination.goToNextPage()}
                            disabled={!pagination.hasNextPage}
                            className="h-9 w-9"
                        >
                            <ChevronRight className="size-4" />
                            <span className="sr-only">Next page</span>
                        </Button>
                    </div>
                </div>
            </div>
        </div>
    )
}

function WorkflowGrid({ workflows }: { workflows: Workflow[] }) {
    const gridRef = useRef<HTMLDivElement>(null)
    // Polling refetches keep the same ids; only a new page or filter should
    // replay the entrance, not every background refresh.
    const workflowKey = workflows.map((workflow) => workflow.id).join(",")

    useGSAP(() => {
        const cards = gridRef.current?.children
        if (!cards?.length || prefersReducedMotion()) return

        gsap.fromTo(
            cards,
            { y: 10, opacity: 0 },
            {
                y: 0,
                opacity: 1,
                duration: 0.5,
                stagger: 0.05,
                ease: "power2.out",
                overwrite: true,
                clearProps: "transform,opacity",
            },
        )
    }, { dependencies: [workflowKey], scope: gridRef, revertOnUpdate: true })

    return (
        <div ref={gridRef} className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
            {workflows.map((workflow: Workflow) => (
                <WorkflowCard key={workflow.id} workflow={workflow} />
            ))}
        </div>
    )
}

function renderWorkflowListResults(model: Parameters<typeof renderWorkflowsView>[0]) {
    const { activeFiltersCount, isLoading, workflows, searchQuery } = model
    return (
        <div className="flex min-h-0 flex-1 flex-col">
            {isLoading && workflows.length === 0 ? (
                <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
                    {[...Array(9)].map((_, i) => (
                        <WorkflowCardSkeleton key={i} />
                    ))}
                </div>
            ) : workflows.length === 0 ? (
                <EmptyState
                    title="No workflows found"
                    description={
                        activeFiltersCount > 0 || searchQuery
                            ? "Try adjusting your search query or filters"
                            : "Create your first workflow to get started"
                    }
                />
            ) : (
                <WorkflowGrid workflows={workflows} />
            )}
        </div>
    )
}
