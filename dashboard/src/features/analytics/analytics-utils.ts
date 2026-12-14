import { formatMilliseconds } from "@/lib/utils"

const integerFormatter = new Intl.NumberFormat("en-US")

export function formatInteger(value = 0) {
    return integerFormatter.format(Number.isFinite(value) ? value : 0)
}

export function formatJobsPerWorkflow(totalJobs: number, totalWorkflows: number) {
    return formatApproximateRate(totalJobs, totalWorkflows, "job", "jobs", "workflow")
}

// Final-attempt duration summed over terminal jobs only, divided by the
// same terminal population: retry attempts of unfinished jobs never enter
// either side.
export function formatAverageTerminalRuntime(totalTerminalDurationMs: number, totalJobs: number) {
    if (!Number.isFinite(totalTerminalDurationMs) || !Number.isFinite(totalJobs) || totalTerminalDurationMs < 0 || totalJobs <= 0) {
        return null
    }
    return formatMilliseconds(totalTerminalDurationMs / totalJobs)
}

// Final-attempt lines summed over logged terminal jobs, divided by that
// same logged population.
export function formatTerminalLogsPerLoggedJob(totalTerminalLogs: number, totalLoggedJobs: number) {
    return formatApproximateRate(totalTerminalLogs, totalLoggedJobs, "log", "logs", "logged job")
}

function formatApproximateRate(
    total: number,
    divisor: number,
    singularItem: string,
    pluralItem: string,
    unit: string,
) {
    if (!Number.isFinite(total) || !Number.isFinite(divisor) || total <= 0 || divisor <= 0) {
        return null
    }

    const rate = total / divisor
    if (rate < 1) {
        return `<1 ${singularItem} per ${unit}`
    }

    const roundedRate = Math.round(rate)
    const item = roundedRate === 1 ? singularItem : pluralItem
    return `~${formatInteger(roundedRate)} ${item} per ${unit}`
}

export function formatWorkflowKind(kind: string) {
    return kind
        .toLowerCase()
        .split("_")
        .map((word) => word.charAt(0).toUpperCase() + word.slice(1))
        .join(" ")
}

export function withTerminalJobActivity<T extends { total_jobs: number }>(items: T[] = []) {
    return items.filter((item) => Number.isFinite(item.total_jobs) && item.total_jobs > 0)
}

export function truncateWorkflowLabel(value: string) {
    return value.length > 18 ? `${value.slice(0, 17)}…` : value
}
