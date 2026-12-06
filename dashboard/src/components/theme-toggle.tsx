"use client"

import { useEffect, useRef } from "react"
import { Moon, Sun } from "lucide-react"
import { useTheme } from "next-themes"
import gsap from "gsap"

import { Button } from "@/components/ui/button"
import { prefersReducedMotion } from "@/lib/motion"

/** Matches the color transition in globals.css. */
const themeTransitionDuration = 300

export function ThemeToggle() {
    const { resolvedTheme, setTheme } = useTheme()
    // Tracks the last requested theme so two clicks inside one transition
    // alternate instead of computing from a stale resolvedTheme.
    const themeTargetRef = useRef<"light" | "dark" | null>(null)
    const transitionTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)

    useEffect(() => {
        themeTargetRef.current = resolvedTheme === "dark" ? "dark" : "light"
    }, [resolvedTheme])

    useEffect(() => () => {
        if (transitionTimerRef.current) clearTimeout(transitionTimerRef.current)
        document.documentElement.classList.remove("theme-transition")
    }, [])

    // The resolved theme already honours a saved preference and falls back to
    // the default (system) theme, so a single click always flips what is shown.
    const nextTheme = resolvedTheme === "dark" ? "light" : "dark"

    const toggleTheme = (event: React.MouseEvent<HTMLButtonElement>) => {
        const current = themeTargetRef.current ?? (resolvedTheme === "dark" ? "dark" : "light")
        const next = current === "dark" ? "light" : "dark"
        themeTargetRef.current = next

        if (prefersReducedMotion()) {
            setTheme(next)
            return
        }

        // Fade the palette instead of covering the page: on-screen content stays
        // visible while the colors crossfade to the new theme.
        const root = document.documentElement
        root.classList.add("theme-transition")
        setTheme(next)
        if (transitionTimerRef.current) clearTimeout(transitionTimerRef.current)
        transitionTimerRef.current = setTimeout(() => {
            root.classList.remove("theme-transition")
            transitionTimerRef.current = null
        }, themeTransitionDuration + 50)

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
