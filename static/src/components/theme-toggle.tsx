"use client";

import { useEffect, useRef, useState } from "react";
import { Moon, Sun } from "lucide-react";
import { useTheme } from "next-themes";
import gsap from "gsap";

import { Button } from "@/components/ui/button";
import { prefersReducedMotion } from "@/lib/motion";

type ViewTransitionHandle = {
  finished: Promise<void>;
  skipTransition: () => void;
};

type ViewTransitionDocument = Document & {
  startViewTransition?: (_update: () => void) => ViewTransitionHandle;
};

function clearRevealOrigin() {
  const root = document.documentElement;
  delete root.dataset.themeTransition;
  root.style.removeProperty("--theme-reveal-x");
  root.style.removeProperty("--theme-reveal-y");
  root.style.removeProperty("--theme-reveal-radius");
}

// Same circular reveal as the dashboard toggle (PR #304): the new theme is
// clipped in from the button via a View Transition, and GSAP pops the button.
export function ThemeToggle() {
  const { resolvedTheme, setTheme } = useTheme();
  // Tracks the last requested theme so two clicks during one reveal
  // alternate instead of computing from a stale resolvedTheme.
  const [themeTarget, setThemeTarget] = useState<"light" | "dark">(resolvedTheme === "dark" ? "dark" : "light");
  const themeTargetRef = useRef(themeTarget);
  // A request stays pending until its own callback commits. Neither an older
  // skipped callback nor a resolvedTheme update in that window may overwrite
  // the latest requested target.
  const pendingTargetRef = useRef<"light" | "dark" | null>(null);
  const requestRef = useRef(0);
  const revealRef = useRef<ViewTransitionHandle | null>(null);

  useEffect(() => {
    if (pendingTargetRef.current !== null) return;
    const target = resolvedTheme === "dark" ? "dark" : "light";
    themeTargetRef.current = target;
    setThemeTarget(target);
  }, [resolvedTheme]);

  useEffect(() => () => {
    // Invalidate the pending request before skipping: skipTransition runs a
    // not-yet-run update callback, which must not commit after unmount.
    requestRef.current += 1;
    pendingTargetRef.current = null;
    try { revealRef.current?.skipTransition(); } catch { /* already finished */ }
    revealRef.current = null;
    clearRevealOrigin();
  }, []);

  // The resolved theme already honours a saved preference and falls back to
  // the default theme, so a single click always flips what is shown.
  // Label the next click, not the settled theme: during a reveal those differ.
  const nextTheme = themeTarget === "dark" ? "light" : "dark";

  const toggleTheme = (event: React.MouseEvent<HTMLButtonElement>) => {
    const request = ++requestRef.current;
    const next = themeTargetRef.current === "dark" ? "light" : "dark";
    themeTargetRef.current = next;
    setThemeTarget(next);

    const startViewTransition = (document as ViewTransitionDocument).startViewTransition;
    if (prefersReducedMotion() || typeof startViewTransition !== "function") {
      // A reveal may already be running when motion is turned off; skip it
      // and clear its marker so later transitions do not reuse the circle.
      try { revealRef.current?.skipTransition(); } catch { /* already finished */ }
      revealRef.current = null;
      clearRevealOrigin();
      pendingTargetRef.current = null;
      setTheme(next);
      return;
    }

    const rect = event.currentTarget.getBoundingClientRect();
    const originX = rect.left + rect.width / 2;
    const originY = rect.top + rect.height / 2;
    const radius =
      Math.hypot(
        Math.max(originX, window.innerWidth - originX),
        Math.max(originY, window.innerHeight - originY),
      ) + 24;

    pendingTargetRef.current = next;
    const root = document.documentElement;
    root.dataset.themeTransition = "true";
    root.style.setProperty("--theme-reveal-x", `${originX}px`);
    root.style.setProperty("--theme-reveal-y", `${originY}px`);
    root.style.setProperty("--theme-reveal-radius", `${radius}px`);

    // A second click mid-reveal skips the running snapshot instead of
    // stacking transitions.
    try { revealRef.current?.skipTransition(); } catch { /* already finished */ }
    revealRef.current = null;

    // Apply the class inside the callback so the incoming snapshot already
    // shows the new theme; the old page stays visible around the circle.
    const transition = startViewTransition.call(document, () => {
      // Skipping a transition does not cancel its callback, so ignore a
      // request that a newer click has already superseded.
      if (requestRef.current !== request) return;
      root.classList.toggle("dark", next === "dark");
      root.style.colorScheme = next;
      pendingTargetRef.current = null;
      setTheme(next);
    });
    revealRef.current = transition;
    // Skipping (or unmounting mid-reveal) rejects `finished`; consume that
    // rejection while still clearing the handle when it settles.
    void transition.finished.catch(() => undefined).finally(() => {
      if (revealRef.current === transition) revealRef.current = null;
      if (requestRef.current === request) clearRevealOrigin();
    });

    gsap.fromTo(
      event.currentTarget,
      { scale: 0.9 },
      { scale: 1, duration: 0.45, ease: "back.out(3)", clearProps: "transform" },
    );
  };

  return (
    <Button
      // The label depends on the resolved theme, which only exists on the
      // client; the server renders the opposite-action label.
      suppressHydrationWarning
      aria-label={`Switch to ${nextTheme} theme`}
      className="relative rounded-full"
      onClick={toggleTheme}
      size="icon"
      title={`Switch to ${nextTheme} theme`}
      type="button"
      variant="ghost"
    >
      <Sun className="h-[1.2rem] w-[1.2rem] rotate-0 scale-100 opacity-100 transition-[transform,opacity] dark:-rotate-90 dark:scale-95 dark:opacity-0" />
      <Moon className="absolute h-[1.2rem] w-[1.2rem] rotate-90 scale-95 opacity-0 transition-[transform,opacity] dark:rotate-0 dark:scale-100 dark:opacity-100" />
    </Button>
  );
}
