"use client"

import { useEffect, useRef } from "react"
import { Moon, Sun } from "lucide-react"
import { useTheme } from "next-themes"
import gsap from "gsap"

import { Button } from "@/components/ui/button"
import { prefersReducedMotion } from "@/lib/motion"

type ViewTransitionHandle = {
    finished: Promise<void>
    skipTransition: () => void
}

type ViewTransitionDocument = Document & {
    startViewTransition?: (_update: () => void) => ViewTransitionHandle
}

export function ThemeToggle() {
    const { resolvedTheme, setTheme } = useTheme()
    // Tracks the last requested theme so two clicks during one reveal
    // alternate instead of computing from a stale resolvedTheme.
    const themeTargetRef = useRef<"light" | "dark" | null>(null)
    const revealRef = useRef<ViewTransitionHandle | null>(null)

    useEffect(() => {
        themeTargetRef.current = resolvedTheme === "dark" ? "dark" : "light"
    }, [resolvedTheme])

    useEffect(() => () => {
        try { revealRef.current?.skipTransition() } catch { /* already finished */ }
        revealRef.current = null
    }, [])

    // The resolved theme already honours a saved preference and falls back to
    // the default (system) theme, so a single click always flips what is shown.
    const nextTheme = resolvedTheme === "dark" ? "light" : "dark"

    const toggleTheme = (event: React.MouseEvent<HTMLButtonElement>) => {
        const current = themeTargetRef.current ?? (resolvedTheme === "dark" ? "dark" : "light")
        const next = current === "dark" ? "light" : "dark"
        themeTargetRef.current = next

        const startViewTransition = (document as ViewTransitionDocument).startViewTransition
        if (prefersReducedMotion() || typeof startViewTransition !== "function") {
            setTheme(next)
            return
        }

        const rect = event.currentTarget.getBoundingClientRect()
        const originX = rect.left + rect.width / 2
        const originY = rect.top + rect.height / 2
        const radius =
            Math.hypot(
                Math.max(originX, window.innerWidth - originX),
                Math.max(originY, window.innerHeight - originY),
            ) + 24

        const root = document.documentElement
        root.style.setProperty("--theme-reveal-x", `${originX}px`)
        root.style.setProperty("--theme-reveal-y", `${originY}px`)
        root.style.setProperty("--theme-reveal-radius", `${radius}px`)

        // A second click mid-reveal skips the running snapshot instead of
        // stacking transitions.
        try { revealRef.current?.skipTransition() } catch { /* already finished */ }
        revealRef.current = null

        // Apply the class inside the callback so the incoming snapshot already
        // shows the new theme; the old page stays visible around the circle.
        const transition = startViewTransition.call(document, () => {
            root.classList.toggle("dark", next === "dark")
            root.style.colorScheme = next
            setTheme(next)
        })
        revealRef.current = transition
        // Skipping (or unmounting mid-reveal) rejects `finished`; consume that
        // rejection while still clearing the handle when it settles.
        void transition.finished.catch(() => undefined).finally(() => {
            if (revealRef.current === transition) revealRef.current = null
        })

        gsap.fromTo(
            event.currentTarget,
            { scale: 0.9 },
            { scale: 1, duration: 0.45, ease: "back.out(3)", clearProps: "transform" },
        )
    }

    return (
        <Button
            variant="ghost"
            size="icon"
            className="rounded-full"
            onClick={toggleTheme}
            aria-label={`Switch to ${nextTheme} theme`}
            title={`Switch to ${nextTheme} theme`}
        >
            <Sun className="h-[1.2rem] w-[1.2rem] rotate-0 scale-100 opacity-100 transition-[transform,opacity] dark:-rotate-90 dark:scale-95 dark:opacity-0" />
            <Moon className="absolute h-[1.2rem] w-[1.2rem] rotate-90 scale-95 opacity-0 transition-[transform,opacity] dark:rotate-0 dark:scale-100 dark:opacity-100" />
        </Button>
    )
}
