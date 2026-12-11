"use client";

import { useRef, type ReactNode } from "react";
import gsap from "gsap";
import { useGSAP } from "@gsap/react";
import { ScrollTrigger } from "gsap/ScrollTrigger";

gsap.registerPlugin(useGSAP, ScrollTrigger);

const TICKS = [
  "workflow.build_invoice · completed in 42s",
  "job.lease · renewed by execution-worker-2",
  "outbox.publish · committed to kafka/jobs",
  "heartbeat.api · 200 OK in 18ms",
  "retained logs · indexed in ClickHouse",
] as const;

/**
 * Homepage motion, taste rules: one hero entrance, one pinned lifecycle
 * moment, one word-reveal tagline. Everything else is hover CSS. Reduced
 * motion never hides content: hidden states are only applied by GSAP inside
 * the no-preference branch, which matchMedia reverts when the query flips.
 */
export function LandingMotion({ children }: { children: ReactNode }) {
  const scopeRef = useRef<HTMLDivElement>(null);

  useGSAP(
    () => {
      if (typeof window.matchMedia !== "function") return;

      const mm = gsap.matchMedia();
      mm.add(
        {
          motionOk: "(prefers-reduced-motion: no-preference)",
          isDesktop: "(min-width: 901px)",
        },
        (context) => {
          if (!context.conditions?.motionOk) return undefined;

          // Hero entrance, once on load.
          gsap
            .timeline({ defaults: { ease: "power3.out" } })
            .fromTo(
              "[data-enter]",
              { autoAlpha: 0, y: 34 },
              { autoAlpha: 1, y: 0, duration: 0.9, stagger: 0.09, clearProps: "transform,visibility" },
              0.1,
            )
            .fromTo(
              ".hero-visual img",
              { scale: 1.15 },
              { scale: 1, duration: 1.4, ease: "power2.out", clearProps: "scale" },
              0.2,
            );

          // Live event ticker under the hero command.
          const tick = scopeRef.current?.querySelector<HTMLElement>("[data-tick]");
          if (tick) {
            let index = 0;
            gsap
              .timeline({ repeat: -1, repeatDelay: 2.6 })
              .to(tick, { autoAlpha: 0, y: -8, duration: 0.3, ease: "power2.in" })
              .call(() => {
                index = (index + 1) % TICKS.length;
                tick.textContent = TICKS[index];
              })
              .fromTo(tick, { autoAlpha: 0, y: 8 }, { autoAlpha: 1, y: 0, duration: 0.3, ease: "power2.out" });
          }

          // Giant outline word drifts behind the hero as it leaves.
          gsap.fromTo(".hero-word", { xPercent: 2 }, {
            xPercent: -4,
            ease: "none",
            scrollTrigger: { trigger: ".hero", start: "top top", end: "bottom top", scrub: true },
          });

          // Signal-strip counters. GSAP revert restores inline styles but
          // not textContent, so the matchMedia cleanup below puts the
          // server-rendered numbers back if motion turns off mid-count.
          const counterOriginals: Array<{ el: HTMLElement; text: string | null }> = [];
          scopeRef.current?.querySelectorAll<HTMLElement>("[data-count]").forEach((el) => {
            counterOriginals.push({ el, text: el.textContent });
            const target = Number(el.dataset.count);
            const suffix = el.dataset.suffix ?? "";
            const state = { value: 0 };
            gsap.to(state, {
              value: target,
              duration: 1.2,
              ease: "power2.out",
              scrollTrigger: { trigger: el, start: "top 88%", once: true },
              onUpdate: () => {
                el.textContent = `${Math.round(state.value)}${suffix}`;
              },
            });
          });

          // Tagline word reveal, scrubbed in reading order.
          gsap.fromTo(
            ".tagline-word",
            { opacity: 0.16 },
            {
              opacity: 1,
              stagger: 0.06,
              ease: "none",
              clearProps: "opacity",
              scrollTrigger: { trigger: ".tagline", start: "top 78%", end: "bottom 45%", scrub: true },
            },
          );

          // Pulses travelling the architecture flow.
          gsap.utils.toArray<HTMLElement>(".flow-pulse").forEach((pulse, i) => {
            gsap.fromTo(
              pulse,
              { x: 0 },
              {
                x: () => (pulse.parentElement as HTMLElement).clientWidth - 8,
                duration: 1.6,
                delay: i * 0.45,
                repeat: -1,
                repeatDelay: 0.6,
                ease: "power1.inOut",
              },
            );
          });

          // Operations terminal lines, typed in once.
          gsap.fromTo(
            "[data-term-line]",
            { autoAlpha: 0, x: -14 },
            {
              autoAlpha: 1,
              x: 0,
              duration: 0.45,
              stagger: 0.16,
              ease: "power2.out",
              clearProps: "transform,visibility",
              scrollTrigger: { trigger: ".operations-code", start: "top 75%", once: true },
            },
          );

          // Pinned lifecycle (desktop only): stages light up as the line fills.
          if (context.conditions.isDesktop) {
            const wrap = scopeRef.current?.querySelector<HTMLElement>("[data-lifecycle]");
            if (wrap) {
              gsap
                .timeline({
                  scrollTrigger: {
                    trigger: wrap,
                    start: "top 12%",
                    end: "+=1200",
                    pin: true,
                    pinSpacing: true,
                    scrub: 0.6,
                    invalidateOnRefresh: true,
                  },
                })
                .fromTo(wrap.querySelector(".lifecycle-progress"), { scaleY: 0 }, { scaleY: 1, ease: "none", duration: 1 }, 0)
                .fromTo(
                  wrap.querySelectorAll("[data-stage]"),
                  { opacity: 0.35 },
                  { opacity: 1, stagger: 0.22, ease: "none", duration: 0.18 },
                  0,
                );
            }
          }

          const refresh = () => ScrollTrigger.refresh();
          window.addEventListener("load", refresh);
          return () => {
            window.removeEventListener("load", refresh);
            for (const { el, text } of counterOriginals) el.textContent = text;
          };
        },
      );

      return () => mm.revert();
    },
    { scope: scopeRef },
  );

  return <div ref={scopeRef}>{children}</div>;
}
