"use client"

import { useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore, type ReactNode, type RefObject } from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import Link from "next/link"
import { usePathname, useSearchParams } from "next/navigation"
import { ArrowRight, LockKeyhole, RefreshCw, UserCheck, UserX, WifiOff } from "lucide-react"
import { toast } from "sonner"

import { DotThink } from "@/components/dot-think"
import { Button } from "@/components/ui/button"
import { queryKeys } from "@/lib/api/query-keys"
import { cn } from "@/lib/utils"
import { notificationStore } from "@/features/notifications/notification-reconciliation"
import { resetWorkflowSession } from "@/features/workflows/workflow-freshness"
import { accountIsCurrent, accountView, bootstrapAccount, clearWorkflowCursor, finishWorkflowCursorReset, initialAccountView, leaveAccountView, subscribeAccount } from "./account-coordination"
import { AuthDivider, AuthShell } from "./auth-shell"

export function AccountBoundary({ children }: { children: ReactNode }) {
    const view = useSyncExternalStore(subscribeAccount, accountView, initialAccountView)
    const lifetime = useRef<AbortController | null>(null)
    const restoreFocus = useRef(false)
    const accountOpen = useRef(false)
    const headingRef = useRef<HTMLHeadingElement>(null)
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

    // A user-triggered verification replaces the focused button with the loader;
    // once it settles, move focus to the recovery heading so keyboard and
    // screen-reader users land on the outcome instead of the document body.
    // A rejected session retiring an open account unmounts the focused control
    // the same way, so that transition lands on the signed-out heading too.
    useEffect(() => {
        if (view.account) {
            accountOpen.current = true
            restoreFocus.current = false
            return
        }
        if (view.state === "checking") return
        const expired = accountOpen.current && view.state === "signed-out"
        accountOpen.current = false
        if (!expired && !restoreFocus.current) return
        restoreFocus.current = false
        headingRef.current?.focus()
    }, [view.account, view.state])

    return (
        <>
            <p role="status" className="sr-only">{view.state === "checking" ? (view.promptToken ? "Another tab is changing the account" : "Verifying your account") : ""}</p>
            {view.account ? (
                <AccountQueries key={view.account.token} account={view.account}>{children}</AccountQueries>
            ) : view.state === "checking" ? (
                <AccountLoading promptToken={view.promptToken} />
            ) : (
                <AccountStateScreen
                    state={view.state}
                    promptToken={view.promptToken}
                    headingRef={headingRef}
                    onContinue={(token) => {
                        restoreFocus.current = true
                        void bootstrapAccount(true, token, lifetime.current?.signal)
                    }}
                    onRetry={() => {
                        restoreFocus.current = true
                        // The recovery screen still holds the token the user already
                        // confirmed; retry that account instead of prompting again.
                        void bootstrapAccount(Boolean(view.promptToken), view.promptToken, lifetime.current?.signal)
                    }}
                />
            )}
        </>
    )
}

// Account verification happens before any route content can mount, so a
// route-shaped skeleton would show the wrong page. A small brand loader fills
// that gap; once the account is verified the route renders its own skeleton.
function AccountLoading({ promptToken }: { promptToken?: string }) {
    return (
        <main
            className="flex min-h-svh flex-col items-center justify-center gap-7 bg-background px-4 motion-safe:animate-in motion-safe:fade-in motion-safe:duration-200"
            aria-busy={promptToken ? undefined : true}
        >
            <DotThink
                aria-hidden="true"
                size={120}
                density={11}
                dotSize={3}
                duration={3.4}
                color="#71717a"
            />
            {promptToken && (
                <Button asChild variant="outline" size="lg" className="h-11 rounded-full active:scale-[0.98]">
                    <Link href="/login?reconnect=1">
                        Reconnect
                        <ArrowRight aria-hidden="true" />
                    </Link>
                </Button>
            )}
        </main>
    )
}

const statePresentation = {
    continue: {
        icon: UserCheck,
        title: "Another account is ready",
        description: "Continue to load the current account.",
        iconClass: "border-sky-500/20 bg-sky-500/10 text-sky-600 dark:text-sky-400",
    },
    "signed-out": {
        icon: UserX,
        title: "You're signed out",
        description: "You are signed out of this dashboard.",
        iconClass: "border-border bg-muted text-muted-foreground",
    },
    locked: {
        icon: LockKeyhole,
        title: "Verify your account",
        description: "Reconnect to verify your account before continuing.",
        iconClass: "border-amber-500/20 bg-amber-500/10 text-amber-600 dark:text-amber-400",
    },
    unavailable: {
        icon: WifiOff,
        title: "Couldn't verify your account",
        description: "The account could not be verified. Use HTTPS or localhost with Web Locks and site storage enabled.",
        iconClass: "border-destructive/20 bg-destructive/10 text-destructive",
    },
} as const

type RecoveryState = Exclude<ReturnType<typeof accountView>["state"], "checking">

function AccountStateScreen({ state, promptToken, headingRef, onContinue, onRetry }: {
    state: RecoveryState
    promptToken?: string
    headingRef: RefObject<HTMLHeadingElement | null>
    onContinue: (_token: string) => void
    onRetry: () => void
}) {
    const presentation = statePresentation[state]
    const Icon = presentation.icon
    const reconnect = state !== "signed-out"
    const primary = state === "continue" || state === "unavailable"
    const actionClass = "group h-11 w-full rounded-full active:scale-[0.98]"
    const arrow = <ArrowRight aria-hidden="true" className="transition-transform motion-safe:group-hover:translate-x-0.5" />
    return (
        <AuthShell>
            <div className="flex flex-col items-center gap-7 text-center">
                <div className={cn("flex size-14 items-center justify-center rounded-full border motion-safe:animate-in motion-safe:fade-in motion-safe:zoom-in-75 motion-safe:duration-500", presentation.iconClass)}>
                    <Icon aria-hidden="true" className="size-6" />
                </div>
                <div className="space-y-2">
                    <h1 ref={headingRef} tabIndex={-1} className="text-[28px] font-semibold leading-tight tracking-tight">{presentation.title}</h1>
                    <p role="status" className="text-sm leading-relaxed text-muted-foreground">{presentation.description}</p>
                </div>
                <AuthDivider />
                <div className="flex w-full flex-col gap-2.5">
                    {state === "signed-out" && (
                        <Button asChild size="lg" className={actionClass}>
                            <Link href="/login">Sign in{arrow}</Link>
                        </Button>
                    )}
                    {state === "unavailable" && (
                        <Button size="lg" className={actionClass} onClick={onRetry}>
                            <RefreshCw aria-hidden="true" />
                            Try again
                        </Button>
                    )}
                    {state === "continue" && promptToken && (
                        <Button size="lg" className={actionClass} onClick={() => onContinue(promptToken)}>
                            Continue{arrow}
                        </Button>
                    )}
                    {reconnect && (
                        <Button asChild variant={primary ? "outline" : "default"} size="lg" className={actionClass}>
                            <Link href="/login?reconnect=1">
                                Reconnect
                                {!primary && arrow}
                            </Link>
                        </Button>
                    )}
                    {state !== "continue" && promptToken && (
                        <Button variant="outline" size="lg" className={actionClass} onClick={() => onContinue(promptToken)}>Continue</Button>
                    )}
                </div>
            </div>
        </AuthShell>
    )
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
