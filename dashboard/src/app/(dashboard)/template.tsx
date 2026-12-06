"use client"

import { useRef } from "react"
import gsap from "gsap"
import { useGSAP } from "@gsap/react"

import { prefersReducedMotion } from "@/lib/motion"

gsap.registerPlugin(useGSAP)

/**
 * Next remounts a template on navigation, so every dashboard route gets a
 * short entrance without animating the persistent header.
 */
export default function DashboardTemplate({ children }: { children: React.ReactNode }) {
    const pageRef = useRef<HTMLDivElement>(null)

    useGSAP(() => {
        if (prefersReducedMotion()) return
        gsap.fromTo(
            pageRef.current,
            { opacity: 0, y: 8 },
            {
                opacity: 1,
                y: 0,
                duration: 0.28,
                ease: "power2.out",
                clearProps: "transform,opacity",
            },
        )
    }, { scope: pageRef })

    return (
        <div ref={pageRef} className="flex min-h-0 w-full flex-1 flex-col">
            {children}
        </div>
    )
}
