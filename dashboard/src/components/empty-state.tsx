"use client"

import { useRef } from "react"
import gsap from "gsap"
import { useGSAP } from "@gsap/react"
import { Sparkles } from "lucide-react"

import { cn } from "@/lib/utils"
import { prefersReducedMotion } from "@/lib/motion"

gsap.registerPlugin(useGSAP)

export function EmptyState({
    title,
    description,
    className
}: {
    title: string
    description: string
    className?: string
}) {
    const scopeRef = useRef<HTMLDivElement>(null)

    useGSAP(() => {
        if (prefersReducedMotion()) return

        const timeline = gsap.timeline()
        timeline
            .fromTo("[data-empty-enter]", { opacity: 0, y: 20 }, { opacity: 1, y: 0, duration: 0.5, ease: "power2.out", clearProps: "transform,opacity" }, 0)
            .fromTo("[data-empty-title]", { opacity: 0 }, { opacity: 1, duration: 0.5, ease: "power2.out", clearProps: "opacity" }, 0.2)
            .fromTo("[data-empty-desc]", { opacity: 0 }, { opacity: 1, duration: 0.5, ease: "power2.out", clearProps: "opacity" }, 0.3)

        const loops = [
            gsap.fromTo("[data-empty-icon]",
                { boxShadow: "0 0 0 0 color-mix(in oklab, var(--primary) 0%, transparent)" },
                { boxShadow: "0 0 0 10px color-mix(in oklab, var(--primary) 12%, transparent)", duration: 1.5, ease: "sine.inOut", yoyo: true, repeat: -1 }),
            gsap.fromTo("[data-empty-halo]",
                { scale: 1 },
                { scale: 1.1, duration: 2, ease: "sine.inOut", yoyo: true, repeat: -1 }),
            gsap.fromTo("[data-empty-blob]",
                { borderRadius: "30% 70% 70% 30% / 30% 30% 70% 70%" },
                { borderRadius: "70% 30% 30% 70% / 70% 70% 30% 30%", duration: 4, ease: "sine.inOut", yoyo: true, repeat: -1 }),
        ]

        if (typeof window.matchMedia !== "function") return
        const media = window.matchMedia("(prefers-reduced-motion: reduce)")
        const stopOnReduce = (event: MediaQueryListEvent) => {
            if (!event.matches) return
            timeline.revert()
            loops.forEach((loop) => loop.revert())
        }
        media.addEventListener("change", stopOnReduce)
        return () => media.removeEventListener("change", stopOnReduce)
    }, { scope: scopeRef })

    return (
        <div
            ref={scopeRef}
            className={cn(
                "flex flex-1 flex-col items-center justify-center h-full w-full",
                "rounded-2xl border border-dashed",
                "bg-linear-to-b from-muted/10 to-muted/20",
                className,
            )}
        >
            <div
                data-empty-enter
                className="flex flex-col items-center text-center max-w-md mx-auto p-8"
            >
                <div
                    data-empty-icon
                    className="relative flex h-16 w-16 items-center justify-center rounded-full bg-primary/10 mb-6"
                >
                    <div
                        data-empty-halo
                        className="absolute inset-0 rounded-full bg-primary/5"
                    />
                    <Sparkles className="h-8 w-8 text-primary" />
                </div>

                <h2
                    data-empty-title
                    className="text-2xl font-semibold tracking-tight mb-3"
                >
                    {title}
                </h2>

                <p
                    data-empty-desc
                    className="text-muted-foreground leading-relaxed"
                >
                    {description}
                </p>

                <div
                    data-empty-blob
                    className="absolute opacity-20"
                    style={{
                        borderRadius: "30% 70% 70% 30% / 30% 30% 70% 70%",
                        filter: "blur(8px)",
                        zIndex: -1,
                        background: "radial-gradient(circle, color-mix(in oklab, var(--primary) 20%, transparent) 0%, transparent 70%)",
                    }}
                />
            </div>
        </div>
    )
}
