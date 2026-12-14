"use client"

import {
    Activity,
    Clock3,
    Gauge,
    RefreshCw,
    ScrollText,
} from "lucide-react"

import { AnalyticsMetricCard } from "@/features/analytics/analytics-metric-card"
import { WorkflowAnalyticsCardsSkeleton } from "@/features/analytics/analytics-skeletons"
import {
    formatAverageTerminalRuntime,
    formatInteger,
    formatTerminalLogsPerLoggedJob,
} from "@/features/analytics/analytics-utils"

import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
    Card,
    CardAction,
    CardDescription,
    CardHeader,
    CardTitle,
} from "@/components/ui/card"
import { Skeleton } from "@/components/ui/skeleton"

import type { WorkflowAnalytics } from "@/features/analytics/types"
import { cn, formatMilliseconds } from "@/lib/utils"

type WorkflowAnalyticsPanelProps = {
    analytics?: WorkflowAnalytics
    error?: Error | null
    isLoading: boolean
    isFetching?: boolean
    logRetention: boolean
    onRetry: () => void
    workflowKind: string
}

export function WorkflowAnalyticsPanel({
    analytics,
    error,
    isLoading,
    isFetching = false,
    logRetention,
    onRetry,
    workflowKind,
}: WorkflowAnalyticsPanelProps) {
    return (
        <section className="flex flex-col gap-3" aria-labelledby="workflow-analytics-title">
            <div className="flex items-start justify-between gap-4">
                <div className="flex min-w-0 flex-col gap-1">
                    <h2 id="workflow-analytics-title" className="text-sm font-medium">
                        Workflow analytics
                    </h2>
                    <p className="text-xs text-muted-foreground">
                        Lifetime execution signals from the existing workflow aggregate
                    </p>
                </div>
                {isLoading ? (
                    <Skeleton className="h-5 w-16 shrink-0 rounded-full" />
                ) : !error && analytics ? (
                    <Badge variant="secondary">Lifetime</Badge>
                ) : null}
            </div>

            <WorkflowAnalyticsContent analytics={analytics} error={error} isLoading={isLoading} isFetching={isFetching} logRetention={logRetention} onRetry={onRetry} workflowKind={workflowKind} />
        </section>
    )
}

function getLogHelper(logRetention: boolean, totalTerminalLogs: number, totalLoggedJobs: number) {
    if (!logRetention) {
        return "Retention disabled"
    }
    const logsPerLoggedJob = formatTerminalLogsPerLoggedJob(totalTerminalLogs, totalLoggedJobs)
    return logsPerLoggedJob ? `${logsPerLoggedJob} (final attempt)` : "No logged jobs yet"
}

function WorkflowAnalyticsContent({ analytics, error, isLoading, isFetching, logRetention, onRetry, workflowKind }: WorkflowAnalyticsPanelProps) {
    if (isLoading) return <WorkflowAnalyticsCardsSkeleton workflowKind={workflowKind} />
    if (error) return (
        <Card className="gap-4 py-4">
            <CardHeader className="px-4">
                <CardTitle className="text-sm">Analytics unavailable</CardTitle>
                <CardDescription>{error.message}</CardDescription>
                <CardAction>
                    <Button variant="outline" size="sm" onClick={onRetry} disabled={isFetching}>
                        <RefreshCw data-icon="inline-start" className={cn(isFetching && "animate-spin")} />
                        Try again
                    </Button>
                </CardAction>
            </CardHeader>
        </Card>
    )
    if (!analytics) return (
        <Card className="gap-4 py-4">
            <CardHeader className="px-4">
                <CardTitle className="text-sm">No analytics yet</CardTitle>
                <CardDescription>
                    Metrics will appear after this workflow records its first completed execution.
                </CardDescription>
            </CardHeader>
        </Card>
    )
    const totalJobs = analytics.total_jobs
    const totalLogs = analytics.total_joblogs
    const totalRuntime = analytics.total_job_execution_duration_ms
    const averageTerminalRuntime = formatAverageTerminalRuntime(analytics.total_terminal_duration_ms, totalJobs)

    return (
        <>
            <div className={cn("grid grid-cols-1 gap-3 sm:grid-cols-2", workflowKind === "CONTAINER" ? "xl:grid-cols-4" : "xl:grid-cols-3")}>
                <AnalyticsMetricCard
                    label="Job executions"
                    value={formatInteger(totalJobs)}
                    helper="Completed, failed, or canceled after starting"
                    icon={Activity}
                />
                <AnalyticsMetricCard
                    label="Total runtime"
                    value={formatMilliseconds(totalRuntime)}
                    helper={totalRuntime > 0 ? "All attempts incl. retries" : "No execution time recorded"}
                    icon={Clock3}
                />
                <AnalyticsMetricCard
                    label="Average terminal runtime"
                    value={averageTerminalRuntime ?? "—"}
                    helper={averageTerminalRuntime ? "Final attempt of terminal jobs" : "No terminal jobs yet"}
                    icon={Gauge}
                />
                {workflowKind === "CONTAINER" && (
                    <AnalyticsMetricCard
                        label="Captured logs"
                        value={formatInteger(totalLogs)}
                        helper={getLogHelper(logRetention, analytics.total_terminal_logs, analytics.total_logged_jobs)}
                        icon={ScrollText}
                    />
                )}
            </div>
            {workflowKind === "CONTAINER" && !logRetention && (
                <p className="flex items-center gap-2 text-xs text-muted-foreground">
                    <ScrollText className="size-3.5 shrink-0" />
                    With retention disabled, container output is discarded and does not count toward analytics.
                </p>
            )}
        </>
    )
}
