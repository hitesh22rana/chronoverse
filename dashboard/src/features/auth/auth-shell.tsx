"use client"

import { useRef, type ReactNode } from "react"
import Link from "next/link"
import gsap from "gsap"
import { useGSAP } from "@gsap/react"

import { cn } from "@/lib/utils"
import { prefersReducedMotion } from "@/lib/motion"

gsap.registerPlugin(useGSAP)

// Shared shell for every signed-out screen (account gate, login, signup)
// so they flow into each other without the page jumping: linked wordmark
// on top, bare centered content below. No card anywhere.
export function AuthShell({ children }: { children: ReactNode }) {
    const shellRef = useRef<HTMLElement>(null)
    const wordmarkClass = "bg-gradient-to-b from-neutral-900 to-neutral-700 bg-clip-text text-transparent font-bold tracking-tight transition-opacity hover:opacity-75 dark:from-neutral-600 dark:to-white"

    // Same entrance as the dashboard route template, so signing in and
    // landing feel like one motion system. Runs once per mount; account
    // state swaps inside the gate do not replay it.
    useGSAP(() => {
        if (prefersReducedMotion() || document.visibilityState !== "visible") return
        gsap.fromTo(
            shellRef.current,
            { opacity: 0, y: 8 },
            {
                opacity: 1,
                y: 0,
                duration: 0.28,
                ease: "power2.out",
                clearProps: "transform,opacity",
            },
        )
    }, { scope: shellRef })

    return (
        <main ref={shellRef} className="relative flex min-h-svh flex-col bg-background px-6 py-10 text-foreground sm:px-10">
            <Link href="/" className={cn("text-2xl md:text-3xl", wordmarkClass)}>Chronoverse</Link>
            <div className="flex flex-1">
                <div className="m-auto w-full max-w-xs">{children}</div>
            </div>
        </main>
    )
}

export function AuthDivider() {
    return (
        <div aria-hidden="true" className="flex w-full items-center gap-3">
            <span className="flex-1 border-t border-foreground/20" />
            <span className="size-1 rounded-full bg-muted-foreground/60" />
            <span className="flex-1 border-t border-foreground/20" />
        </div>
    )
}
