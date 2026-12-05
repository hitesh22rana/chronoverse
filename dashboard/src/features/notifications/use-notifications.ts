"use client"

import { useInfiniteQuery, useMutation, useQueryClient, type QueryState } from "@tanstack/react-query"
import { accountCsrf, accountIsCurrent, accountView } from "@/features/auth/account-coordination"
import { toast } from "sonner"

import { isUnknownWrite, notificationAction, notificationStore, useNotificationView } from "./notification-reconciliation"
import { useUsers } from "@/features/users/use-users"

import { fetchApi, fetchApiJson } from "@/lib/api/client"
import { apiEndpoints, withQuery } from "@/lib/api/endpoints"
import { queryRefetchIntervals } from "@/lib/api/query-policy"
import { queryKeys } from "@/lib/api/query-keys"
import type { NotificationsResponse } from "@/features/notifications/types"
import {
    batchNotificationIds,
    flattenNotifications,
} from "@/features/notifications/notification-data"
import { canReceiveNotifications } from "@/features/users/user-preferences"

type UseNotificationsOptions = {
    poll?: boolean
    preservePageError?: boolean
}

function requireCurrentView(current: () => boolean) {
    if (!current()) throw new DOMException("Notification view retired", "AbortError")
}

// Automatic refresh would clear the forward error without reading the missing page.
function canRefreshNotifications({ state }: { state: QueryState }) {
    return state.status !== "error" || state.fetchMeta?.fetchMore?.direction !== "forward"
}

function notificationRefreshPolicy(poll: boolean, preservePageError: boolean) {
    const canRefresh = preservePageError ? canRefreshNotifications : () => true
    return {
        refetchInterval: poll ? (query: { state: QueryState }) => canRefresh(query) && queryRefetchIntervals.notifications : false as const,
        refetchOnMount: canRefresh,
        refetchOnReconnect: canRefresh,
    }
}

export function useNotifications({ poll = false, preservePageError = false }: UseNotificationsOptions = {}) {
    // Keep the authoritative User query observed while notifications are open or polling.
    useUsers()
    const queryClient = useQueryClient()

    const store = notificationStore(queryClient)
    const view = useNotificationView(queryClient)
    const { session, user } = view
    const account = accountView().account
    const enabled = view.phase === "idle" && canReceiveNotifications(user)
    const isCurrent = () => !session.aborted && accountIsCurrent(account) && store.snapshot().revision === view.revision && enabled

    const query = useInfiniteQuery<NotificationsResponse, Error>({
        queryKey: [...queryKeys.notifications, user?.email, user?.notification_preference, view.revision],
        queryFn: async ({ pageParam, signal }) => {
            requireCurrentView(isCurrent)
            const params = new URLSearchParams()
            if (pageParam) {
                params.set("cursor", String(pageParam))
            }

            return fetchApiJson<NotificationsResponse>(
                withQuery(apiEndpoints.notifications, params),
                "failed to fetch notifications",
                { signal },
            )
        },
        initialPageParam: null,
        getNextPageParam: (lastPage) => lastPage?.cursor || null,
        ...notificationRefreshPolicy(poll, preservePageError),
        refetchIntervalInBackground: false,
        enabled,
    })

    // oxlint-disable-next-line react-doctor/query-mutation-missing-invalidation -- Settlement retires the old cursor chain through the coordinator.
    const markAsReadMutation = useMutation({
        networkMode: "always",
        mutationFn: async ({ ids, current, session, account }: {
            ids: string[]
            current: () => boolean
            session: AbortSignal
            account: ReturnType<typeof accountView>["account"]
        }) => {
            const results = await notificationAction(session, (signal, checkBudget) => {
                let csrf: Promise<string> | undefined
                return Promise.all(batchNotificationIds(ids).map(async (batch) => {
                    let dispatched = false
                    try {
                        requireCurrentView(current)
                        if (account && !csrf) csrf = accountCsrf(account, signal)
                        const headers = csrf ? { "X-CSRF-Token": await csrf } : undefined
                        await fetchApi(apiEndpoints.notifications, "failed to mark notifications as read", {
                            method: "PUT",
                            body: JSON.stringify({ ids: batch }),
                            headers,
                            signal,
                            beforeDispatch: () => {
                                requireCurrentView(current)
                                checkBudget()
                                dispatched = true
                            },
                        })
                        return { success: true, unknown: false }
                    } catch (error) {
                        return { success: false, unknown: dispatched && isUnknownWrite(error) }
                    }
                }))
            })
            if (session.aborted || !accountIsCurrent(account)) return
            const unknown = results.some((result) => result.unknown)
            const failed = results.some((result) => !result.success)
            if (failed) {
                toast.error(unknown ? "Some notifications may have been marked as read. The dashboard will check again."
                    : "Could not mark all selected notifications as read.")
            }
            if (results.some((result) => result.success) || unknown) store.markSettled(session, unknown)
        },
    })

    return {
        notifications: enabled ? flattenNotifications(query.data?.pages) : [],
        revision: view.revision,
        isLoading: view.phase === "checking" || query.isLoading,
        error: query.error,
        canRead: enabled,
        unavailable: view.phase === "unavailable",
        uncertain: view.uncertain,
        retryPreference: store.retry,
        markUncertain: view.markUncertain,
        refetch: () => isCurrent() ? query.refetch() : undefined,
        fetchNextPage: () => isCurrent() ? query.fetchNextPage() : undefined,
        isFetchingNextPage: query.isFetchingNextPage,
        isFetchNextPageError: query.isFetchNextPageError,
        hasNextPage: enabled && query.hasNextPage,
        markAsRead: (ids: string[]) => {
            if (ids.length && isCurrent()) markAsReadMutation.mutate({ ids, current: isCurrent, session, account })
        },
    }
}
