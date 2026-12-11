"use client"

import { useRef } from "react"
import Link from "next/link"
import { Bell, User } from "lucide-react"
import gsap from "gsap"
import { useGSAP } from "@gsap/react"

import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { ThemeToggle } from "@/components/theme-toggle"
import { prefersReducedMotion } from "@/lib/motion"

import { useNotifications } from "@/features/notifications/use-notifications"

gsap.registerPlugin(useGSAP)
interface HeaderProps {
    notificationsOpen?: boolean
    onNotificationsClick: () => void
    onProfileClick: () => void
}

export function Header({ notificationsOpen = false, onNotificationsClick, onProfileClick }: HeaderProps) {
    const { notifications } = useNotifications({ poll: true, preservePageError: notificationsOpen })
    const count = notifications.length || 0
    const headerRef = useRef<HTMLElement>(null)
    const badgeRef = useRef<HTMLSpanElement>(null)

    // Pop the badge when the unread count changes so new notifications read as
    // an arrival rather than a silent number swap.
    useGSAP(() => {
        if (count === 0 || prefersReducedMotion()) return
        gsap.fromTo(
            badgeRef.current,
            { scale: 0.4, autoAlpha: 0 },
            { scale: 1, autoAlpha: 1, duration: 0.4, ease: "back.out(2)", clearProps: "transform,opacity,visibility" },
        )
    }, { dependencies: [count], scope: headerRef, revertOnUpdate: true })

    return (
        <header ref={headerRef} className="flex h-16 items-center gap-4 border-b md:px-6 px-4">
            <Link href="/" className="text-2xl md:text-3xl bg-clip-text text-transparent text-center bg-gradient-to-b from-neutral-900 to-neutral-700 dark:from-neutral-600 dark:to-white font-sans py-2 md:py-10 relative z-20 font-bold tracking-tight">Chronoverse</Link>
            <div className="ml-auto flex items-center gap-2">
                <ThemeToggle />
                <Button
                    variant="ghost"
                    size="icon"
                    className="relative rounded-full"
                    onClick={onNotificationsClick}
                >
                    <Bell className="h-5 w-5" />
                    {count > 0 && (
                        <Badge
                            ref={badgeRef}
                            variant="destructive"
                            className="absolute right-0 top-0 size-4 rounded-full p-0 flex items-center justify-center text-xs overflow-visible"
                        >
                            {count > 9 ?
                                <span className="absolute top-0 -right-0.5">
                                    9+
                                </span>
                                : (
                                    <span>
                                        {count}
                                    </span>
                                )}
                        </Badge>
                    )}
                    <span className="sr-only">Notifications</span>
                </Button>
                <Button
                    variant="ghost"
                    size="icon"
                    className="rounded-full"
                    onClick={onProfileClick}
                >
                    <User className="h-5 w-5" />
                    <span className="sr-only">Profile</span>
                </Button>
            </div>
        </header>
    )
}
