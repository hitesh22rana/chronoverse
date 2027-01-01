"use client"

import { formatDistanceToNow } from "date-fns"
import { AlertTriangle, Clock, Database, Globe, HeartPulse, Shield, Workflow } from "lucide-react"

import { Badge } from "@/components/ui/badge"
import { Card, CardContent, CardFooter } from "@/components/ui/card"
import { Separator } from "@/components/ui/separator"

import { WorkflowAnalyticsPanel } from "@/features/analytics/workflow-analytics-panel"
import type { WorkflowAnalytics } from "@/features/analytics/types"
import type { StatusMeta } from "@/features/jobs/job-status"
import { getStatusLabel } from "@/features/jobs/job-status"
import { isWorkflowRunnable, type Workflow as WorkflowRecord } from "@/features/workflows/types"

import { cn } from "@/lib/utils"
import { cronCadenceLabel } from "@/features/workflows/cron-schedule"

type WorkflowDetailsCardProps = {
    workflow: WorkflowRecord
    status?: string
    statusMeta: StatusMeta
    analytics?: WorkflowAnalytics
    analyticsError?: Error | null
    isAnalyticsLoading: boolean
    isAnalyticsFetching: boolean
    onRetryAnalytics: () => void
}

export function WorkflowDetailsCard({
    workflow,
    status,
    statusMeta,
    analytics,
    analyticsError,
    isAnalyticsLoading,
    isAnalyticsFetching,
    onRetryAnalytics,
}: WorkflowDetailsCardProps) {
    const runnable = isWorkflowRunnable(workflow)
    // Authoritative quiescence comes from the server: it records
    // schedule_quiesced_at when a worker finds no future occurrence for
    // the current generation and clears it when scheduling resumes.
    // There is deliberately no next-occurrence line: a preview-computed
    // occurrence is not the queued job, and the jobs list shows the real
    // next scheduled run.
    const scheduleQuiesced = runnable && Boolean(workflow.schedule_quiesced_at)
    // One line, never the same schedule twice: the named cadence when it
    // has one, else the expression itself.
    const cadence = cronCadenceLabel(workflow.schedule.cron_expression)
    return (
        <Card>
            <CardContent className="space-y-4">
                <div className="grid grid-cols-1 lg:grid-cols-6 gap-4">
                    <div className="space-y-2">
                        <span className="text-sm font-medium">Workflow kind</span>
                        <div className="text-sm text-muted-foreground flex items-center gap-2">
                            {workflow.kind === "HEARTBEAT" ? (
                                <HeartPulse className="h-4 w-4" />
                            ) : (
                                <Workflow className="h-4 w-4" />
                            )}
                            {workflow.kind}
                        </div>
                    </div>
                    <div className="space-y-2">
                        <span className="text-sm font-medium">Execution schedule</span>
                        <div className="flex items-start gap-2 text-sm text-muted-foreground">
                            <Clock className="mt-0.5 h-4 w-4 shrink-0" />
                            <span className="min-w-0">
                                {cadence ?? (
                                    <>
                                        {'Cron "'}
                                        <span className="font-mono text-xs tracking-tight">{workflow.schedule.cron_expression}</span>
                                        {'"'}
                                    </>
                                )}
                            </span>
                        </div>
                        {scheduleQuiesced && (
                            <span className="block text-xs font-medium leading-4 text-amber-600 dark:text-amber-400">
                                Scheduling stopped · no future occurrence
                            </span>
                        )}
                    </div>
                    <div className="space-y-2">
                        <span className="text-sm font-medium">Timezone</span>
                        <div className="flex items-center gap-2 text-sm text-muted-foreground">
                            <Globe className="h-4 w-4 shrink-0" />
                            <span className="truncate">{workflow.schedule.timezone}</span>
                        </div>
                    </div>
                    <div className="space-y-2">
                        <span className="text-sm font-medium">Status</span>
                        <Badge className={cn("text-sm flex items-center h-5", statusMeta.badgeClass)}>
                            <statusMeta.icon className={statusMeta.iconClass} />
                            {getStatusLabel(status, "workflow")}
                        </Badge>
                    </div>
                    <div className="space-y-2">
                        <span className="text-sm font-medium">Max consecutive failures allowed</span>
                        <div className="text-sm text-muted-foreground flex items-center gap-2">
                            <Shield className="h-4 w-4" />
                            {workflow.max_consecutive_job_failures_allowed}
                        </div>
                    </div>
                    <div className="space-y-2">
                        <span className="text-sm font-medium">Log retention</span>
                        <div className="text-sm text-muted-foreground flex items-center gap-2">
                            <Database className="h-4 w-4" />
                            {workflow.log_retention ? "Enabled" : "Disabled"}
                        </div>
                    </div>
                </div>

                <Separator />

                <div className="space-y-2">
                    <span className="text-sm font-medium">Configuration</span>
                    <div className="text-sm text-muted-foreground">
                        <pre className="bg-muted p-3 rounded-xl overflow-auto text-xs">
                            {workflow.payload
                                ? JSON.stringify(JSON.parse(workflow.payload), null, 2)
                                : "No configuration available"}
                        </pre>
                    </div>
                </div>

                <Separator />

                <WorkflowAnalyticsPanel
                    analytics={analytics}
                    error={analyticsError}
                    isLoading={isAnalyticsLoading}
                    isFetching={isAnalyticsFetching}
                    logRetention={workflow.log_retention}
                    onRetry={() => onRetryAnalytics()}
                    workflowKind={workflow.kind}
                />

                <Separator />

                <div className="space-y-2">
                    <div className="flex items-center justify-between mb-1">
                        <div className="flex items-center text-orange-600 dark:text-orange-400">
                            <AlertTriangle className="h-3.5 w-3.5 mr-1.5" />
                            <span className="text-sm font-medium">Failure tracking</span>
                        </div>
                        {/* The API omits a zero failure count, so the fallback is load-bearing. */}
                        <span className="text-sm font-medium">
                            {workflow.consecutive_job_failures_count ?? 0} /{" "}
                            {workflow.max_consecutive_job_failures_allowed}
                        </span>
                    </div>
                    <div className="w-full bg-gray-200 dark:bg-gray-700 rounded-full h-1.5">
                        <div
                            className="bg-orange-500 h-1.5 rounded-full"
                            style={{
                                width: `${(workflow.consecutive_job_failures_count ?? 0) / workflow.max_consecutive_job_failures_allowed * 100}%`,
                            }}
                        />
                    </div>
                </div>
            </CardContent>
            <CardFooter className="text-xs text-muted-foreground border-t">
                <span className="ml-auto">
                    Last updated{" "}
                    {formatDistanceToNow(new Date(workflow.updated_at), { addSuffix: true })}
                </span>
            </CardFooter>
        </Card>
    )
}
