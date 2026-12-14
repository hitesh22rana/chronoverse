"use client"

import { useRef } from "react"
import {
    Activity,
    ChartNoAxesColumnIncreasing,
    Clock3,
    ScrollText,
    Workflow,
} from "lucide-react"
import gsap from "gsap"
import { useGSAP } from "@gsap/react"
import {
    Cell,
    Label,
    Pie,
    PieChart,
} from "@/components/ui/recharts"

import {
    Card,
    CardContent,
    CardDescription,
    CardHeader,
    CardTitle,
} from "@/components/ui/card"
import {
    ChartContainer,
    ChartTooltip,
    ChartTooltipContent,
    type ChartConfig,
} from "@/components/ui/chart"
import {
    Empty,
    EmptyDescription,
    EmptyHeader,
    EmptyMedia,
    EmptyTitle,
} from "@/components/ui/empty"

import { AnalyticsMetricCard } from "@/features/analytics/analytics-metric-card"
import {
    divide,
    formatInteger,
    formatJobsPerWorkflow,
    formatLogsPerLoggedJob,
    formatWorkflowKind,
    withTerminalJobActivity,
} from "@/features/analytics/analytics-utils"

import type { UserAnalytics } from "@/features/analytics/types"
import { formatMilliseconds } from "@/lib/utils"
import { prefersReducedMotion } from "@/lib/motion"

gsap.registerPlugin(useGSAP)

const workloadChartConfig = {
    jobs: {
        label: "Terminal jobs",
        color: "var(--chart-1)",
    },
} satisfies ChartConfig

// One kind-to-color map shared by the disc slices and the ranking bars, so
// a kind reads the same color everywhere on the page. Both kind fills are
// darkened past their chart tokens so white text passes AA in both themes.
function kindBarStyle(kind: string) {
    if (kind === "CONTAINER") {
        return { fill: "var(--chart-kind-container)", textClass: "text-white", fillClass: "fill-white" }
    }
    return { fill: "var(--chart-kind-heartbeat)", textClass: "text-white", fillClass: "fill-white" }
}

const topWorkflowsLimit = 10

type UserAnalyticsOverviewProps = {
    analytics: UserAnalytics
}

export function UserAnalyticsOverview({ analytics }: UserAnalyticsOverviewProps) {
    const workloadData = withTerminalJobActivity(analytics.workflow_kinds).map((item) => ({
        ...item,
        display_kind: formatWorkflowKind(item.kind) || "Unknown kind",
        fill: kindBarStyle(item.kind).fill,
    }))
    const topWorkflows = withTerminalJobActivity(analytics.top_workflows)
        .slice(0, topWorkflowsLimit)
    const maxTopJobs = topWorkflows.reduce((max, item) => Math.max(max, item.total_jobs), 0)
    const workloadTotal = workloadData.reduce((sum, item) => sum + item.total_jobs, 0)
    const jobsPerWorkflow = formatJobsPerWorkflow(analytics.total_jobs, analytics.total_workflows)
    const workflowsHelper = jobsPerWorkflow ? `${jobsPerWorkflow} · lifetime incl. deleted` : "No terminal jobs recorded"
    const msPerJob = divide(analytics.total_job_execution_duration_ms, analytics.total_jobs)
    const logsPerLoggedJob = formatLogsPerLoggedJob(analytics.total_joblogs, analytics.total_logged_jobs)
    const logsHelper = logsPerLoggedJob ?? (analytics.total_joblogs > 0
        ? (analytics.total_jobs > 0 ? `Across ${formatInteger(analytics.total_jobs)} terminal jobs` : "No terminal jobs yet")
        : "No logs captured")
    const discRef = useRef<HTMLDivElement>(null)

    // The disc animates as one piece on arrival; recharts' own sweep stays
    // off because it hides slice labels until the sweep completes. The
    // delay lets the drawer slide-in finish first so the motion is visible.
    useGSAP(() => {
        if (prefersReducedMotion() || document.visibilityState !== "visible") return
        gsap.fromTo(discRef.current, { opacity: 0, scale: 0.96 }, { opacity: 1, scale: 1, duration: 0.4, delay: 0.25, ease: "power2.out", clearProps: "transform,opacity" })
    }, { scope: discRef })

    const barsRef = useRef<HTMLUListElement>(null)
    useGSAP(() => {
        if (prefersReducedMotion() || document.visibilityState !== "visible") return
        gsap.fromTo("[data-bar-fill]", { width: 0 }, {
            width: (_index, target) => `${(target as HTMLElement).dataset.width}%`,
            duration: 0.6,
            stagger: 0.06,
            delay: 0.3,
            ease: "power2.out",
        })
    }, { scope: barsRef })

    return (
        <div className="flex flex-col gap-4">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
                <AnalyticsMetricCard
                    label="Workflows"
                    value={formatInteger(analytics.total_workflows)}
                    helper={workflowsHelper}
                    icon={Workflow}
                />
                <AnalyticsMetricCard
                    label="Terminal jobs"
                    value={formatInteger(analytics.total_jobs)}
                    helper={analytics.total_jobs > 0 ? `${formatMilliseconds(Math.round(msPerJob))} average incl. retries` : "No terminal jobs yet"}
                    icon={Activity}
                />
                <AnalyticsMetricCard
                    label="Captured logs"
                    value={formatInteger(analytics.total_joblogs)}
                    helper={logsHelper}
                    icon={ScrollText}
                />
                <AnalyticsMetricCard
                    label="Execution time"
                    value={formatMilliseconds(analytics.total_job_execution_duration_ms)}
                    helper={analytics.total_jobs > 0
                        ? `Across ${formatInteger(analytics.total_jobs)} terminal jobs incl. retries`
                        : (analytics.total_job_execution_duration_ms > 0 ? "All attempts incl. retries" : "No execution time recorded")}
                    icon={Clock3}
                />
            </div>

            <Card>
                <div className="grid xl:grid-cols-[minmax(0,0.62fr)_minmax(0,1.38fr)]">
                    <section className="flex flex-col pb-6">
                        <CardHeader>
                            <CardTitle>Workload mix</CardTitle>
                            <CardDescription>Terminal jobs grouped by workflow kind</CardDescription>
                        </CardHeader>
                        <CardContent className="flex flex-1 flex-col justify-center">
                            {workloadData.length > 0 ? (
                                <>
                                    <div ref={discRef} className="mx-auto w-full max-w-56">
                                    <ChartContainer
                                        config={workloadChartConfig}
                                        className="aspect-square w-full"
                                        role="img"
                                        aria-label={workloadData.map((item) => `${item.display_kind} ${formatInteger(item.total_jobs)}`).join(", ")}
                                    >
                                        <PieChart accessibilityLayer>
                                            <ChartTooltip
                                                cursor={false}
                                                content={<ChartTooltipContent hideLabel />}
                                            />
                                            <Pie
                                                data={workloadData}
                                                dataKey="total_jobs"
                                                nameKey="display_kind"
                                                innerRadius={58}
                                                outerRadius={80}
                                                strokeWidth={4}
                                                isAnimationActive={false}
                                                labelLine={false}
                                                label={({ cx, cy, x, y, innerRadius, outerRadius, payload, value }) => {
                                                    const share = value / workloadTotal
                                                    if (share < 0.12) return <g key="hidden" />
                                                    // x/y is recharts' own point just outside the ring at this
                                                    // slice's midpoint. Build the arc at the ring's middle
                                                    // radius from that direction, flipped on the bottom half
                                                    // so curved text always reads left to right.
                                                    const midRadius = ((innerRadius as number) + (outerRadius as number)) / 2
                                                    const dx = x - cx
                                                    const dy = y - cy
                                                    const length = Math.hypot(dx, dy)
                                                    const ux = dx / length
                                                    const uy = dy / length
                                                    const rotate = (vx: number, vy: number, degrees: number) => {
                                                        const radian = (degrees * Math.PI) / 180
                                                        return {
                                                            x: vx * Math.cos(radian) - vy * Math.sin(radian),
                                                            y: vx * Math.sin(radian) + vy * Math.cos(radian),
                                                        }
                                                    }
                                                    const halfAngle = share * 180
                                                    const flipped = uy > 0
                                                    const behind = rotate(ux, uy, flipped ? halfAngle : -halfAngle)
                                                    const ahead = rotate(ux, uy, flipped ? -halfAngle : halfAngle)
                                                    const start = { x: cx + behind.x * midRadius, y: cy + behind.y * midRadius }
                                                    const aheadPoint = { x: cx + ahead.x * midRadius, y: cy + ahead.y * midRadius }
                                                    const sweep = flipped ? 0 : 1
                                                    const arcId = `workload-slice-${payload.kind}`
                                                    const path = share >= 0.999
                                                        ? `M ${start.x} ${start.y} A ${midRadius} ${midRadius} 0 1 ${sweep} ${cx - behind.x * midRadius} ${cy - behind.y * midRadius} A ${midRadius} ${midRadius} 0 1 ${sweep} ${start.x} ${start.y}`
                                                        : `M ${start.x} ${start.y} A ${midRadius} ${midRadius} 0 ${share > 0.5 ? 1 : 0} ${sweep} ${aheadPoint.x} ${aheadPoint.y}`
                                                    return (
                                                        <g key={payload.kind}>
                                                            <defs>
                                                                <path id={arcId} d={path} fill="none" />
                                                            </defs>
                                                            <text
                                                                data-slice-label
                                                                fontSize={11}
                                                                dominantBaseline="central"
                                                                className={kindBarStyle(payload.kind).fillClass}
                                                            >
                                                                <textPath href={`#${arcId}`} startOffset="50%" textAnchor="middle">
                                                                    {payload.display_kind}
                                                                </textPath>
                                                            </text>
                                                        </g>
                                                    )
                                                }}
                                            >
                                                {workloadData.map((item) => (
                                                    <Cell key={item.kind} fill={item.fill} />
                                                ))}
                                                {/* position="center" uses the chart view box, which matches the Pie's default center. */}
                                                <Label
                                                    position="center"
                                                    content={({ x, y }) => (
                                                        <text
                                                            x={x}
                                                            y={y}
                                                            textAnchor="middle"
                                                            dominantBaseline="middle"
                                                        >
                                                            <tspan
                                                                x={x}
                                                                y={y}
                                                                className="fill-foreground text-2xl font-semibold"
                                                            >
                                                                {formatInteger(analytics.total_jobs)}
                                                            </tspan>
                                                            <tspan
                                                                x={x}
                                                                y={Number(y) + 22}
                                                                className="fill-muted-foreground"
                                                            >
                                                                terminal jobs
                                                            </tspan>
                                                        </text>
                                                    )}
                                                />
                                            </Pie>
                                        </PieChart>
                                    </ChartContainer>
                                    </div>
                                    <ul className="mx-auto flex w-full max-w-56 flex-col gap-1 pt-4" aria-label="Terminal jobs by workflow kind">
                                        {workloadData.map((item) => (
                                            <li key={item.kind} className="flex items-center gap-2 text-xs">
                                                <span aria-hidden="true" className="size-2.5 shrink-0 rounded-full" style={{ backgroundColor: item.fill }} />
                                                <span className="truncate">{item.display_kind}</span>
                                                <span className="ml-auto font-mono tabular-nums">
                                                    {formatInteger(item.total_jobs)} · {Math.round((item.total_jobs / workloadTotal) * 100)}%
                                                </span>
                                            </li>
                                        ))}
                                    </ul>
                                </>
                            ) : (
                                <Empty className="min-h-64 border-0 p-4 md:p-6">
                                    <EmptyHeader>
                                        <EmptyMedia variant="icon">
                                            <Activity />
                                        </EmptyMedia>
                                        <EmptyTitle className="text-base">
                                            No terminal job activity yet
                                        </EmptyTitle>
                                        <EmptyDescription>
                                            Run a workflow to see terminal jobs grouped by workflow kind.
                                        </EmptyDescription>
                                    </EmptyHeader>
                                </Empty>
                            )}
                        </CardContent>
                    </section>

                    <section className="flex flex-col border-t pt-6 xl:border-l xl:border-t-0 xl:pt-0">
                        <CardHeader>
                            <CardTitle>Most active workflows</CardTitle>
                            <CardDescription>
                                Top {topWorkflowsLimit} ranked by durable terminal-job count
                            </CardDescription>
                        </CardHeader>
                        <CardContent>
                            {topWorkflows.length > 0 ? (
                                <ul ref={barsRef} className="flex flex-col gap-2 pt-5">
                                    {topWorkflows.map((item) => (
                                        <li key={item.workflow_id} data-workflow-bar className="flex items-center gap-3">
                                            <div
                                                className="relative h-8 flex-1 overflow-hidden rounded-md bg-muted"
                                                title={item.workflow_name}
                                            >
                                                <div
                                                    data-bar-fill
                                                    data-width={(item.total_jobs / maxTopJobs) * 100}
                                                    className="absolute inset-y-0 left-0 flex items-center overflow-hidden rounded-md"
                                                    style={{
                                                        width: `${(item.total_jobs / maxTopJobs) * 100}%`,
                                                        backgroundColor: kindBarStyle(item.kind).fill,
                                                    }}
                                                >
                                                    <span data-bar-name className={`truncate pl-3 text-xs font-medium ${kindBarStyle(item.kind).textClass}`}>
                                                        {item.workflow_name}
                                                    </span>
                                                </div>
                                            </div>
                                            <span data-bar-value className="w-8 shrink-0 text-right font-mono text-sm font-medium tabular-nums">
                                                {formatInteger(item.total_jobs)}
                                            </span>
                                        </li>
                                    ))}
                                </ul>
                            ) : (
                                <Empty className="min-h-64 border-0 p-4 md:p-6">
                                    <EmptyHeader>
                                        <EmptyMedia variant="icon">
                                            <ChartNoAxesColumnIncreasing />
                                        </EmptyMedia>
                                        <EmptyTitle className="text-base">
                                            No workflow activity yet
                                        </EmptyTitle>
                                        <EmptyDescription>
                                            Complete a workflow run to see your most active workflows ranked here.
                                        </EmptyDescription>
                                    </EmptyHeader>
                                </Empty>
                            )}
                        </CardContent>
                    </section>
                </div>
            </Card>
        </div>
    )
}
