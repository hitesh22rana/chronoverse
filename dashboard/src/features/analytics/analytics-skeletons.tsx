import {
    Card,
    CardContent,
    CardHeader,
} from "@/components/ui/card"
import { Skeleton } from "@/components/ui/skeleton"

import { cn } from "@/lib/utils"

const userMetricSkeletons = [
    { id: "workflows", valueWidth: "w-12" },
    { id: "jobs", valueWidth: "w-16" },
    { id: "logs", valueWidth: "w-16" },
    { id: "runtime", valueWidth: "w-20" },
] as const

const workflowMetricSkeletons = [
    { id: "jobs", valueWidth: "w-20" },
    { id: "runtime", valueWidth: "w-24" },
    { id: "average", valueWidth: "w-16" },
    { id: "logs", valueWidth: "w-20" },
] as const

export function UserAnalyticsOverviewSkeleton() {
    return (
        <div className="flex flex-col gap-4">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
                {userMetricSkeletons.map(({ id, valueWidth }) => (
                    <Card key={id} className="gap-4 py-4">
                        <CardHeader className="grid grid-cols-[1fr_auto] px-4">
                            <Skeleton className="h-5 w-24" />
                            <Skeleton className="size-8 rounded-full" />
                        </CardHeader>
                        <CardContent className="flex flex-col gap-1 px-4">
                            <Skeleton className={cn("h-8", valueWidth)} />
                            <Skeleton className="h-4 w-full max-w-44" />
                        </CardContent>
                    </Card>
                ))}
            </div>
            <Card>
                <div className="grid xl:grid-cols-[minmax(0,0.62fr)_minmax(0,1.38fr)]">
                    <section className="flex flex-col pb-6">
                        <CardHeader>
                            <Skeleton className="h-5 w-28" />
                            <Skeleton className="h-3.5 w-64 max-w-full" />
                        </CardHeader>
                        <CardContent className="flex flex-1 flex-col justify-center">
                            <div className="mx-auto grid aspect-square w-full max-w-56 place-items-center">
                                <Skeleton className="aspect-square w-[71%] max-w-40 rounded-full" />
                            </div>
                        </CardContent>
                    </section>
                    <section className="flex flex-col border-t pt-6 xl:border-l xl:border-t-0 xl:pt-0">
                        <CardHeader>
                            <Skeleton className="h-5 w-40" />
                            <Skeleton className="h-3.5 w-72 max-w-full" />
                        </CardHeader>
                        <CardContent>
                            <div className="flex flex-col gap-2 pt-5">
                                {["100%", "66%", "50%", "16%"].map((width) => (
                                    <div key={width} className="flex items-center gap-3">
                                        <div className="relative h-8 flex-1">
                                            <Skeleton className="absolute inset-y-0 left-0 rounded-md" style={{ width }} />
                                        </div>
                                        <Skeleton className="h-4 w-8" />
                                    </div>
                                ))}
                            </div>
                        </CardContent>
                    </section>
                </div>
            </Card>
        </div>
    )
}

export function WorkflowAnalyticsCardsSkeleton({ workflowKind }: { workflowKind?: string } = {}) {
    // Heartbeat workflows have no captured-logs card to placeholder.
    const skeletons = workflowMetricSkeletons.filter(
        ({ id }) => id !== "logs" || workflowKind === "CONTAINER" || workflowKind === undefined,
    )
    return (
        <div className={cn("grid grid-cols-1 gap-3 sm:grid-cols-2", workflowKind === "HEARTBEAT" ? "xl:grid-cols-3" : "xl:grid-cols-4")}>
            {skeletons.map(({ id, valueWidth }) => (
                <Card key={id} className="gap-4 py-4">
                    <CardHeader className="grid grid-cols-[1fr_auto] px-4">
                        <Skeleton className="h-5 w-28" />
                        <Skeleton className="size-8 rounded-full" />
                    </CardHeader>
                    <CardContent className="flex flex-col gap-1 px-4">
                        <Skeleton className={cn("h-7", valueWidth)} />
                        <Skeleton className="h-3 w-full max-w-44" />
                    </CardContent>
                </Card>
            ))}
        </div>
    )
}
