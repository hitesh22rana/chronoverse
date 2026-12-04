"use client"

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"

import { fetchApi, fetchApiJson } from "@/lib/api/client"
import { apiEndpoints } from "@/lib/api/endpoints"
import { queryStaleTimes } from "@/lib/api/query-policy"
import { queryKeys } from "@/lib/api/query-keys"
import type { UpdateUserDetails, User } from "@/features/users/types"

import { notificationStore, useNotificationView } from "@/features/notifications/notification-reconciliation"

export function useUsers() {
    const client = useQueryClient()
    const store = notificationStore(client)
    const view = useNotificationView(client)
    const getUserQuery = useQuery<User, Error>({
        queryKey: queryKeys.user,
        queryFn: async ({ signal }) => {
            const user = await fetchApiJson<User>(apiEndpoints.users, "failed to fetch user", { signal })
            signal.throwIfAborted()
            store.observe(user)
            return user
        },
        enabled: view.phase !== "checking",
        staleTime: queryStaleTimes.user,
    })

    // oxlint-disable-next-line react-doctor/query-mutation-missing-invalidation -- The coordinator reads User after settlement and replaces notification pages.
    const updateUser = useMutation({
        networkMode: "always",
        mutationFn: async ({ updatedUser, session }: { updatedUser: UpdateUserDetails; session: AbortSignal }) => {
            return store.preference(session, updatedUser.notification_preference, (signal, beforeDispatch) => fetchApi(apiEndpoints.users, "failed to update user", {
                method: "PUT",
                body: JSON.stringify(updatedUser),
                signal,
                beforeDispatch,
            }))
        },
        onSuccess: (applied, { session }) => {
            if (applied && !session.aborted) toast.success("user updated successfully")
        },
        onError: (error, { session }) => {
            if (!session.aborted) toast.error(error.message)
        },
    })

    if (getUserQuery.error instanceof Error) {
        toast.error(getUserQuery.error.message)
    }

    return {
        user: view.user,
        session: view.session,
        preferenceUnavailable: view.phase === "unavailable",
        retryPreference: store.retry,
        isLoading: getUserQuery.isLoading,
        error: getUserQuery.error,
        refetch: getUserQuery.refetch,
        updateUser: (updatedUser: UpdateUserDetails, onSuccess?: () => void) => {
            if (view.session.aborted || store.snapshot().writing) return
            updateUser.mutate({ updatedUser, session: view.session }, {
                onSuccess: (applied, { session }) => { if (applied && !session.aborted) onSuccess?.() },
            })
        },
        isUpdating: view.writing || updateUser.isPending,
        updateError: updateUser.error,
    }
}
