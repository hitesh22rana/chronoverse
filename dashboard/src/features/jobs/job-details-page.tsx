"use client"

import { Fragment } from "react"
import Link from "next/link"
import { useParams, useRouter } from "next/navigation"
import { format, formatDistanceToNow } from "date-fns"
import {
    RefreshCw,
    ArrowLeft,
    AlertTriangle,
    Bot,
    Hand
} from "lucide-react"

import { Button } from "@/components/ui/button"
import {
    Card,
    CardContent,
    CardHeader,
    CardTitle
} from "@/components/ui/card"
import { Badge } from "@/components/ui/badge"
import { Skeleton } from "@/components/ui/skeleton"
import { LogsViewer } from "@/features/logs/logs-viewer"
import { JobStatusBadge } from "@/features/jobs/job-status-badge"

import type { Job } from "./types"

import { useJobDetails } from "@/features/jobs/use-job-details"
import { useWorkflowDetails } from "@/features/workflows/use-workflow-details"

export default function JobDetailsAndLogsPage() {
    const { workflowId, jobId } = useParams() as { workflowId: string, jobId: string }
    const router = useRouter()

    const {
        job,
        isWorkflowAvailable,
        isLoading: isJobLoading,
        error: jobError,
        refetch: refetchJob
    } = useJobDetails(workflowId, jobId)
    const { workflow } = useWorkflowDetails(workflowId)
    // Heartbeat workflows never emit logs, so their job pages show the job
    // details only. The viewer mounts only once the kind is known to
    // support logs, so it never flashes for heartbeat jobs while loading.
    const showLogs = workflow?.kind === "CONTAINER"

    const handleRefresh = () => {
        refetchJob()
    }

    if (!isWorkflowAvailable) return <Link href="/">Workflow unavailable. Return to workflows</Link>

    if (jobError) {
        return (
            <div className="flex flex-col items-center justify-center h-full p-8">
                <AlertTriangle className="h-12 w-12 text-red-500 mb-4" />
                <h2 className="text-xl font-bold mb-2">Error Loading Job</h2>
                <p className="text-muted-foreground mb-6">
                    {jobError instanceof Error ? jobError.message :
                        "Failed to load job data"}
                </p>
                <div className="flex gap-4">
                    <Button className="cursor-pointer" onClick={() => router.back()}>
                        Go Back
                    </Button>
                    <Button variant="outline" className="cursor-pointer" onClick={handleRefresh}>
                        Try Again
                    </Button>
                </div>
            </div>
        )
    }

    return (
        <div className="flex flex-col flex-1 w-full h-full space-y-6">
            <div className="flex items-center justify-between">
                <div className="flex items-center gap-2">
                    <Link
                        href={`/workflows/${workflowId}?tab=jobs`}
                        prefetch={false}
                        className="h-8 w-8 border rounded-full flex items-center justify-center text-muted-foreground hover:bg-muted/50 transition-colors"
                    >
                        <ArrowLeft className="h-4 w-4" />
                    </Link>
                    <div>
                        <h2 className="text-xl font-bold tracking-tight md:max-w-full max-w-60 w-full truncate">Job: {jobId}</h2>
                        <p className="text-sm text-muted-foreground md:max-w-full max-w-60 w-full truncate">
                            Workflow: {workflowId}
                        </p>
                    </div>
                </div>

                <Button
                    variant="outline"
                    size="sm"
                    className="shrink-0"
                    onClick={handleRefresh}
                >
                    <RefreshCw className="h-4 w-4" />
                    <span className="md:not-sr-only sr-only">Refresh</span>
                </Button>
            </div>

            <div className="w-full h-full flex flex-col flex-1 gap-4">
                <Card>
                    <CardHeader>
                        <div className="flex items-start justify-between gap-4">
                            <div className="flex min-w-0 flex-col gap-2">
                                <CardTitle className="whitespace-nowrap">Job Details</CardTitle>
                                {job ? (
                                    <p className="text-sm text-muted-foreground whitespace-nowrap">
                                        Created {formatDistanceToNow(new Date(job.created_at), { addSuffix: true })}
                                    </p>
                                ) : (
                                    <Skeleton className="h-4.5 w-36" />
                                )}
                            </div>
                            {job ? (
                                <div className="flex shrink-0 flex-col items-end gap-2 sm:flex-row sm:items-center">
                                    <Badge variant="secondary" className="gap-1.5 px-2 py-1">
                                        {job.trigger === "MANUAL" ? (
                                            <Hand className="h-3.5 w-3.5" />
                                        ) : (
                                            <Bot className="h-3.5 w-3.5" />
                                        )}
                                        {job.trigger === "MANUAL" ? "Manual" : "Automatic"}
                                    </Badge>
                                    <JobStatusBadge
                                        status={job.status}
                                        reasonMessage={job.status_reason_message}
                                    />
                                </div>
                            ) : (
                                <div className="flex shrink-0 flex-col items-end gap-2 sm:flex-row sm:items-center">
                                    <Skeleton className="h-6 w-24 rounded-full" />
                                    <Skeleton className="h-6 w-24 rounded-full" />
                                </div>
                            )}
                        </div>
                    </CardHeader>
                    <CardContent className="mt-2">
                        {isJobLoading ? (
                            <Fragment>
                                <Skeleton className="h-4.5 w-20 mb-4 mt-1" />
                                <div className="space-y-3 sm:mb-0 mb-0.5">
                                    {[...Array(5)].map((_, index) => (
                                        <div key={index} className="flex flex-row w-full items-center justify-between">
                                            <Skeleton className="h-4 w-24" />
                                            <Skeleton className="h-4 w-32" />
                                        </div>
                                    ))}
                                </div>
                            </Fragment>
                        ) : job && (
                            <JobTimeline job={job} />
                        )}
                    </CardContent>
                </Card>

                {showLogs && (
                    <LogsViewer
                        key={`${workflowId}:${jobId}`}
                        workflowId={workflowId}
                        jobId={jobId}
                        jobStatus={job?.status}
                        completedAt={job?.completed_at || ""}
                    />
                )}
            </div>
        </div>
    )
}

function formatDuration(start: Date, end: Date): string {
    const diffInSeconds = Math.floor((end.getTime() - start.getTime()) / 1000);

    if (diffInSeconds < 60) {
        return `${diffInSeconds} second${diffInSeconds !== 1 ? 's' : ''}`;
    }

    const minutes = Math.floor(diffInSeconds / 60);
    const seconds = diffInSeconds % 60;

    if (minutes < 60) {
        return `${minutes} minute${minutes !== 1 ? 's' : ''} ${seconds} second${seconds !== 1 ? 's' : ''}`;
    }

    const hours = Math.floor(minutes / 60);
    const remainingMinutes = minutes % 60;

    return `${hours} hour${hours !== 1 ? 's' : ''} ${remainingMinutes} minute${remainingMinutes !== 1 ? 's' : ''}`;
}

function JobTimeline({ job }: { job: Job }) {
    const timestamps = [
        { label: "Created", date: job.created_at, empty: "" },
        { label: "Scheduled", date: job.scheduled_at, empty: "" },
        { label: "Started", date: job.started_at, empty: "Not started yet" },
        { label: "Completed", date: job.completed_at, empty: "Not completed yet" },
    ]
    const duration = job.started_at && job.completed_at ? formatDuration(new Date(job.started_at), new Date(job.completed_at)) : null
    return (
        <div className="space-y-3">
            <h3 className="font-medium text-sm">Timeline</h3>
            <div className="space-y-2">
                {timestamps.map(({ label, date, empty }) => (
                    <div key={label} className="flex justify-between text-sm">
                        <span className="text-muted-foreground">{label}:</span>
                        <span className={date ? undefined : "text-gray-400"}>{date ? format(new Date(date), "MMM d, yyyy HH:mm:ss") : empty}</span>
                    </div>
                ))}
                <div className="flex justify-between text-sm">
                    <span className="text-muted-foreground">Duration:</span>
                    <span className={duration ? undefined : "text-gray-400"}>{duration ?? "Not available"}</span>
                </div>
            </div>
        </div>
    )
}
