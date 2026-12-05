"use client"

import { useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore, type ReactNode } from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import Link from "next/link"
import { usePathname, useSearchParams } from "next/navigation"
import { toast } from "sonner"

import { Button } from "@/components/ui/button"
import { queryKeys } from "@/lib/api/query-keys"
import { notificationStore } from "@/features/notifications/notification-reconciliation"
import { resetWorkflowSession } from "@/features/workflows/workflow-freshness"
import { accountIsCurrent, accountView, bootstrapAccount, clearWorkflowCursor, finishWorkflowCursorReset, initialAccountView, leaveAccountView, subscribeAccount } from "./account-coordination"

export function AccountBoundary({ children }: { children: ReactNode }) {
    const view = useSyncExternalStore(subscribeAccount, accountView, initialAccountView)
    const lifetime = useRef<AbortController | null>(null)
    useEffect(() => {
        const controller = new AbortController()
        lifetime.current = controller
        void bootstrapAccount(false, undefined, controller.signal)
        return () => {
            controller.abort()
            // Strict Mode immediately replaces the controller during effect replay.
            queueMicrotask(() => { if (lifetime.current === controller) leaveAccountView() })
        }
    }, [])

    if (view.account) {
        return <AccountQueries key={view.account.token} account={view.account}>{children}</AccountQueries>
    }
    return (
        <main className="mx-auto flex min-h-svh max-w-md flex-col justify-center gap-4 p-6">
            <h1 className="text-xl font-semibold">Chronoverse</h1>
            <p role="status">{accountMessage(view.state)}</p>
            <div className="flex gap-3">
                <Button asChild variant="outline"><Link href={view.state === "signed-out" ? "/login" : "/login?reconnect=1"}>{view.state === "signed-out" ? "Sign in" : "Reconnect"}</Link></Button>
                {view.promptToken && (
                    <Button onClick={() => { void bootstrapAccount(true, view.promptToken, lifetime.current?.signal) }}>Continue</Button>
                )}
            </div>
        </main>
    )
}

function accountMessage(state: ReturnType<typeof accountView>["state"]) {
    switch (state) {
        case "checking": return "Checking your account…"
        case "continue": return "Continue to load the current account."
        case "signed-out": return "You are signed out of this dashboard."
        case "locked": return "Reconnect to verify your account before continuing."
        case "unavailable": return "The account could not be verified. Use HTTPS or localhost with Web Locks and site storage enabled."
    }
}

function AccountQueries({ account, children }: { account: NonNullable<ReturnType<typeof accountView>["account"]>; children: ReactNode }) {
    const path = usePathname()
    const cursor = useSearchParams().get("cursor")
    const [awaitingCursorReset, setAwaitingCursorReset] = useState(account.workflowCursorReset)
    const hasWorkflowCursor = path === "/" && cursor !== null
    // Next can still expose the previous cursor after the address has been replaced.
    if (awaitingCursorReset && path === "/" && !hasWorkflowCursor) setAwaitingCursorReset(false)
    useLayoutEffect(() => {
        if (!awaitingCursorReset) {
            if (account.workflowCursorReset) finishWorkflowCursorReset(account.token)
            return
        }
        // Back can replace the pending Next update before the workflow list mounts.
        window.addEventListener("popstate", clearWorkflowCursor)
        clearWorkflowCursor()
        return () => window.removeEventListener("popstate", clearWorkflowCursor)
    }, [account.token, account.workflowCursorReset, awaitingCursorReset, path])

    const [client] = useState(() => {
        const client = new QueryClient({ defaultOptions: { queries: { refetchOnWindowFocus: false } } })
        client.setQueryData(queryKeys.user, account.user)
        notificationStore(client).observe(account.user)
        return client
    })
    const attachment = useRef<(() => void) | null>(null)
    useEffect(() => {
        let retired = false
        const retire = () => {
            if (retired) return
            retired = true
            resetWorkflowSession(client)
            notificationStore(client).reset()
            client.clear()
            toast.dismiss()
        }
        attachment.current = retire
        account.signal.addEventListener("abort", retire, { once: true })
        return () => {
            account.signal.removeEventListener("abort", retire)
            queueMicrotask(() => { if (attachment.current === retire) retire() })
        }
    }, [account, client])
    const guard = (event: React.SyntheticEvent) => {
        if (accountIsCurrent(account)) return
        event.preventDefault()
        event.stopPropagation()
    }
    if (awaitingCursorReset && hasWorkflowCursor) return <p role="status">Checking your account…</p>
    return (
        <QueryClientProvider client={client}>
            <div data-account-protected onClickCapture={guard} onSubmitCapture={guard} onKeyDownCapture={guard}>{children}</div>
        </QueryClientProvider>
    )
}
