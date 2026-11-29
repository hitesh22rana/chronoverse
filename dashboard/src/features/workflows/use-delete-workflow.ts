"use client"

import { useMutation, useQueryClient } from "@tanstack/react-query"
import { useRouter } from "next/navigation"
import { toast } from "sonner"

import { fetchApi } from "@/lib/api/client"
import { apiEndpoints } from "@/lib/api/endpoints"
import { queryKeys } from "@/lib/api/query-keys"
import { workflowIdFromPath } from "@/lib/workflow-route"

import { refreshQueries, workflowDescendants, type WorkflowScope } from "./workflow-freshness"

function statusOf(error: unknown) {
    return error instanceof Error && "status" in error ? Number(error.status) : undefined
}

async function checkWorkflowAfterDelete(url: string, signal: AbortSignal) {
    const controller = new AbortController()
    const abort = () => controller.abort(signal.reason)
    signal.addEventListener("abort", abort, { once: true })
    const timeout = setTimeout(() => controller.abort(new DOMException("Verification timed out", "TimeoutError")), 10_000)
    try {
        await fetchApi(url, "failed to verify workflow", { signal: controller.signal })
        return "available"
    } catch (error) {
        const status = statusOf(error)
        if (status === 404) return "missing"
        if (status === 401 || status === 403) return "inaccessible"
        return "unknown"
    } finally {
        clearTimeout(timeout)
        signal.removeEventListener("abort", abort)
    }
}

export function useDeleteWorkflow() {
    const router = useRouter()
    const queryClient = useQueryClient()

    function discardWorkflowReads(scope: WorkflowScope, deleted: boolean) {
        scope.retire(deleted)
        const filters = workflowDescendants(scope.id)
        const cancel = queryClient.cancelQueries(filters)
        void cancel.then(() => { if (scope.isSessionCurrent()) queryClient.removeQueries(filters) })
        if (workflowIdFromPath(window.location.pathname) === scope.id) router.replace("/")
        void refreshQueries(queryClient, { predicate: ({ queryKey: [family] }) =>
            family === queryKeys.workflows.all[0] || family === queryKeys.userAnalytics[0] }, scope.isSessionCurrent)
    }

    return useMutation({
        mutationFn: async (scope: WorkflowScope) => {
            scope.requireCurrent()
            await fetchApi(apiEndpoints.workflows.detail(scope.id), "failed to delete workflow", { method: "DELETE", signal: scope.signal() })
        },
        onSuccess: (_, scope) => {
            if (!scope.isCurrent()) return
            discardWorkflowReads(scope, true)
            toast.success("workflow deleted successfully")
        },
        onError: async (error, scope) => {
            if (!scope.isCurrent()) return
            const status = statusOf(error)
            if (status === 404) {
                discardWorkflowReads(scope, true)
                return
            }
            // An auth or CSRF rejection on DELETE does not prove the resource is gone.
            if (!shouldVerifyDeletion(error, status)) {
                toast.error(error.message)
                return
            }
            const outcome = await checkWorkflowAfterDelete(apiEndpoints.workflows.detail(scope.id), scope.signal())
            if (!scope.isCurrent()) return
            if (outcome === "missing" || outcome === "inaccessible") {
                discardWorkflowReads(scope, outcome === "missing")
                return
            }
            toast.error(outcome === "available"
                ? "Delete request failed. The workflow is still available"
                : "Could not confirm whether the workflow was deleted")
        },
    })
}

function shouldVerifyDeletion(error: Error, status: number | undefined) {
    return error instanceof TypeError || status === 401 || status === 403 ||
        status === 408 || (status !== undefined && status >= 500)
}
