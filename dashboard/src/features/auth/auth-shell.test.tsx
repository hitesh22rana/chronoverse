// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import { AuthShell } from "./auth-shell"

beforeEach(() => {
    // jsdom reports "prerender" and has no matchMedia; a visible document
    // with no motion preference is the state a real first paint is in.
    Object.defineProperty(document, "visibilityState", { value: "visible", configurable: true })
    vi.stubGlobal("matchMedia", (query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }))
})

afterEach(() => {
    cleanup()
    Reflect.deleteProperty(document, "visibilityState")
    vi.unstubAllGlobals()
})

it("renders the wordmark link and its content on a visible document", () => {
    render(<AuthShell><p>Shell content</p></AuthShell>)

    expect(screen.getByRole("link", { name: "Chronoverse" }).getAttribute("href")).toBe("/")
    expect(screen.getByText("Shell content")).toBeTruthy()
})

it("renders without animating when reduced motion is preferred", () => {
    vi.stubGlobal("matchMedia", (query: string) => ({
        matches: query.includes("(prefers-reduced-motion: reduce)"),
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }))

    render(<AuthShell><p>Shell content</p></AuthShell>)

    expect(screen.getByRole("link", { name: "Chronoverse" }).getAttribute("href")).toBe("/")
    expect(screen.getByText("Shell content")).toBeTruthy()
})
