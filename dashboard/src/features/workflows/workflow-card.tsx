"use client"

import Link from "next/link"
import { formatDistanceToNow } from "date-fns"
import { Clock, AlertTriangle, Database, Globe } from "lucide-react"

import {
    Card,
    CardContent,
    CardFooter,
    CardHeader
} from "@/components/ui/card"
import { Badge } from "@/components/ui/badge"
import { Skeleton } from "@/components/ui/skeleton"

import { isWorkflowRunnable, type Workflow } from "@/features/workflows/types"

import { cn } from "@/lib/utils"
import { getStatusMeta, getStatusLabel } from "@/features/jobs/job-status"
import { cronCadenceLabel } from "@/features/workflows/cron-schedule"

interface WorkflowCardProps {
    workflow: Workflow
}

export function WorkflowCard({ workflow }: WorkflowCardProps) {
    const failureCount = workflow.consecutive_job_failures_count ?? 0
    const failureLimit = workflow.max_consecutive_job_failures_allowed

    const status = workflow.terminated_at ? "TERMINATED" : workflow.build_status

    const updatedAt = formatDistanceToNow(new Date(workflow.updated_at), { addSuffix: true })
    const statusMeta = getStatusMeta(status)

    const StatusIcon = statusMeta.icon

    const schedule = cronCadenceLabel(workflow.schedule.cron_expression) ?? `cron "${workflow.schedule.cron_expression}"`
    // Other cards show the configured schedule without claiming it runs.
    const runnable = isWorkflowRunnable(workflow)
    const quiesced = runnable && Boolean(workflow.schedule_quiesced_at)

    return (
        <Link href={`/workflows/${workflow.id}`} prefetch={false} className="block h-full">
            <Card className={cn(
                "h-full relative overflow-hidden transition-all duration-300 pb-4",
                statusMeta.glowClass
            )}>
                <div
                    className="absolute top-3.5 right-3.5 h-2.5 w-2.5 rounded-full"
                    style={{ backgroundColor: statusMeta.dotColor }}
                />

                <CardHeader className="px-4">
                    <div className="flex flex-wrap items-center gap-1.5 mb-2">
                        <Badge
                            variant="outline"
                            className={cn(
                                "px-2 py-0 h-5 font-medium flex items-center gap-1 border-none",
                                statusMeta.badgeClass
                            )}
                        >
                            <StatusIcon className={cn("h-3 w-3", statusMeta.iconClass)} />
                            <span className="text-xs">{getStatusLabel(status, "workflow")}</span>
                        </Badge>

                        <Badge
                            variant="secondary"
                            className="px-2 py-0 h-5 text-xs font-normal"
                        >
                            {workflow.kind}
                        </Badge>
                    </div>

                    <h3 className="text-base font-semibold leading-tight line-clamp-1">
                        {workflow.name}
                    </h3>
                </CardHeader>

                <CardContent className="px-4">
                    <div className="flex items-center text-xs text-muted-foreground mt-1.5">
                        <Clock className="h-3.5 w-3.5 mr-1.5" />
                        <span>{quiesced ? `Automatic scheduling stopped · ${schedule}` : runnable ? `Runs ${schedule}` : schedule}</span>
                    </div>

                    <div className="flex items-center text-xs text-muted-foreground mt-1.5">
                        <Globe className="h-3.5 w-3.5 mr-1.5" />
                        <span>{workflow.schedule.timezone}</span>
                    </div>

                    {workflow.log_retention ? (
                        <div className="flex items-center text-xs text-green-600 dark:text-green-400 mt-1.5">
                            <Database className="h-3.5 w-3.5 mr-1.5" />
                            <span>Logs retained</span>
                        </div>
                    ) : (
                        <div className="flex items-center text-xs text-red-600 dark:text-red-400 mt-1.5">
                            <Database className="h-3.5 w-3.5 mr-1.5" />
                            <span>Logs not retained</span>
                        </div>
                    )}

                    <div className="mt-3">
                        <div className="flex items-center justify-between mb-1">
                            <div className="flex items-center text-orange-600 dark:text-orange-400">
                                <AlertTriangle className="h-3 w-3 mr-1" />
                                <span className="text-xs font-medium">Failures</span>
                            </div>
                            <span className="text-xs font-medium">
                                {failureCount} / {failureLimit}
                            </span>
                        </div>

                        <div className="w-full bg-gray-200 dark:bg-gray-700 rounded-full h-1">
                            <div
                                className="bg-orange-500 h-1 rounded-full"
                                style={{
                                    width: `${(failureCount) / (failureLimit) * 100}%`
                                }}
                            />
                        </div>
                    </div>
                </CardContent>

                {workflow.updated_at && (
                    <CardFooter className="px-4 text-xs text-muted-foreground [.border-t]:pt-2">
                        <span className="ml-auto">
                            Last updated {updatedAt}
                        </span>
                    </CardFooter>
                )}
            </Card>
        </Link>
    )
}

export function WorkflowCardSkeleton() {
    return (
        <Card className="h-full relative overflow-hidden pb-4">
            <Skeleton className="absolute top-3.5 right-3.5 h-2.5 w-2.5 rounded-full" />

            <CardHeader className="px-4">
                <div className="flex flex-wrap gap-1.5 mb-2">
                    <Skeleton className="h-5 w-20 rounded-full" />
                    <Skeleton className="h-5 w-16 rounded-full" />
                </div>
                <Skeleton className="h-6 w-3/4" />
            </CardHeader>

            <CardContent className="px-4">
                <div className="flex items-center mt-1.5">
                    <Skeleton className="h-3.5 w-3.5 mr-1.5 rounded-full" />
                    <Skeleton className="h-3.5 w-32" />
                </div>

                <div className="flex items-center text-xs text-muted-foreground mt-1.5">
                    <Skeleton className="h-3.5 w-3.5 mr-1.5 rounded-full" />
                    <Skeleton className="h-3.5 w-24" />
                </div>

                <div className="flex items-center text-xs text-muted-foreground mt-1.5">
                    <Skeleton className="h-3.5 w-3.5 mr-1.5 rounded-full" />
                    <Skeleton className="h-3.5 w-28" />
                </div>

                <div className="mt-3">
                    <div className="flex items-center justify-between mb-1">
                        <div className="flex">
                            <Skeleton className="h-3.5 w-3.5 mr-0.5 rounded-full" />
                            <Skeleton className="h-3.5 w-16" />
                        </div>
                        <Skeleton className="h-3.5 w-8" />
                    </div>
                    <Skeleton className="h-1 w-full rounded-full" />
                </div>
            </CardContent>

            <CardFooter className="px-4">
                <Skeleton className="h-3.5 w-48 ml-auto" />
            </CardFooter>
        </Card>
    )
}
