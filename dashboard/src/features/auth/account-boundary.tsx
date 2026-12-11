"use client"

import { useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore, type ReactNode, type RefObject } from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import Link from "next/link"
import { usePathname, useSearchParams } from "next/navigation"
import { ArrowRight, LockKeyhole, RefreshCw, UserCheck, UserX, WifiOff } from "lucide-react"
import { toast } from "sonner"

import { DotThink } from "@/components/dot-think"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { queryKeys } from "@/lib/api/query-keys"
import { cn } from "@/lib/utils"
import { notificationStore } from "@/features/notifications/notification-reconciliation"
import { resetWorkflowSession } from "@/features/workflows/workflow-freshness"
import { accountIsCurrent, accountView, bootstrapAccount, clearWorkflowCursor, finishWorkflowCursorReset, initialAccountView, leaveAccountView, subscribeAccount } from "./account-coordination"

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
            className="relative flex min-h-svh flex-col items-center justify-center gap-7 overflow-hidden bg-background px-4 motion-safe:animate-in motion-safe:fade-in motion-safe:duration-200"
            aria-busy={promptToken ? undefined : true}
        >
            <div
                aria-hidden="true"
                className="pointer-events-none absolute left-1/2 top-1/2 size-120 -translate-x-1/2 -translate-y-1/2 rounded-full bg-primary/4 blur-3xl"
            />
            <span className="relative bg-clip-text text-3xl font-bold tracking-tight text-transparent bg-linear-to-b from-neutral-900 to-neutral-700 dark:from-neutral-600 dark:to-white">
                Chronoverse
            </span>
            <DotThink
                aria-hidden="true"
                className="relative"
                size={120}
                density={11}
                dotSize={3}
                duration={3.4}
                color="#71717a"
            />
            <p aria-hidden="true" className="text-sm text-muted-foreground">Checking your account…</p>
            {promptToken && (
                <Button asChild variant="outline">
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
        glowClass: "bg-sky-500/20",
    },
    "signed-out": {
        icon: UserX,
        title: "You're signed out",
        description: "You are signed out of this dashboard.",
        iconClass: "border-border bg-muted text-muted-foreground",
        glowClass: "bg-muted-foreground/10",
    },
    locked: {
        icon: LockKeyhole,
        title: "Verify your account",
        description: "Reconnect to verify your account before continuing.",
        iconClass: "border-amber-500/20 bg-amber-500/10 text-amber-600 dark:text-amber-400",
        glowClass: "bg-amber-500/20",
    },
    unavailable: {
        icon: WifiOff,
        title: "Couldn't verify your account",
        description: "The account could not be verified. Use HTTPS or localhost with Web Locks and site storage enabled.",
        iconClass: "border-destructive/20 bg-destructive/10 text-destructive",
        glowClass: "bg-destructive/20",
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
    return (
        <main className="relative flex min-h-svh items-center justify-center overflow-hidden bg-background px-4 py-12">
            <div aria-hidden="true" className="pointer-events-none absolute inset-0">
                <div className={cn("absolute left-1/2 top-1/3 size-136 -translate-x-1/2 -translate-y-1/2 rounded-full opacity-60 blur-3xl", presentation.glowClass)} />
            </div>
            <div className="relative w-full max-w-md motion-safe:animate-in motion-safe:fade-in motion-safe:zoom-in-95 motion-safe:duration-300">
                <div className="mb-8 flex justify-center">
                    <span className="bg-clip-text text-3xl font-bold tracking-tight text-transparent bg-linear-to-b from-neutral-900 to-neutral-700 dark:from-neutral-200 dark:to-neutral-500">Chronoverse</span>
                </div>
                <Card className="border-border/60 bg-card/80 shadow-xl backdrop-blur-sm">
                    <CardContent className="flex flex-col items-center gap-5 px-6 py-10 text-center sm:px-8">
                        <div className={cn("relative flex size-14 items-center justify-center rounded-2xl border motion-safe:animate-in motion-safe:fade-in motion-safe:zoom-in-75 motion-safe:duration-500", presentation.iconClass)}>
                            <span aria-hidden="true" className={cn("absolute inset-0 -z-10 rounded-2xl blur-xl", presentation.glowClass)} />
                            <Icon aria-hidden="true" className="size-6" />
                        </div>
                        <div className="space-y-2">
                            <h1 ref={headingRef} tabIndex={-1} className="text-xl font-semibold tracking-tight">{presentation.title}</h1>
                            <p role="status" className="text-sm leading-relaxed text-muted-foreground">{presentation.description}</p>
                        </div>
                        <div className="flex w-full flex-col-reverse gap-2 sm:flex-row sm:justify-center">
                            {reconnect && (
                                <Button asChild variant={primary ? "outline" : "default"}>
                                    <Link href="/login?reconnect=1">
                                        Reconnect
                                        {!primary && <ArrowRight aria-hidden="true" />}
                                    </Link>
                                </Button>
                            )}
                            {state === "signed-out" && (
                                <Button asChild>
                                    <Link href="/login">Sign in<ArrowRight aria-hidden="true" /></Link>
                                </Button>
                            )}
                            {state === "unavailable" && (
                                <Button onClick={onRetry}>
                                    <RefreshCw aria-hidden="true" />
                                    Try again
                                </Button>
                            )}
                            {state === "continue" && promptToken && (
                                <Button onClick={() => onContinue(promptToken)}>
                                    Continue
                                    <ArrowRight aria-hidden="true" />
                                </Button>
                            )}
                            {state !== "continue" && promptToken && (
                                <Button variant="outline" onClick={() => onContinue(promptToken)}>Continue</Button>
                            )}
                        </div>
                    </CardContent>
                </Card>
            </div>
        </main>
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
