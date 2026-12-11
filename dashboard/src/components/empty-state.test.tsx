// @vitest-environment jsdom
import { act, cleanup, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"

import { EmptyState } from "./empty-state"

afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
})

it("renders its content without animating when reduced motion is preferred", () => {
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

    render(<EmptyState title="No workflows found" description="Create a workflow to get started." />)

    expect(screen.getByRole("heading", { name: "No workflows found" })).toBeTruthy()
    expect(screen.getByText("Create a workflow to get started.")).toBeTruthy()
})

it("stops its loops when reduced motion turns on after mount", () => {
    let listener: ((_event: { matches: boolean }) => void) | undefined
    vi.stubGlobal("matchMedia", () => ({
        matches: false,
        media: "(prefers-reduced-motion: reduce)",
        onchange: null,
        addEventListener: (_type: string, callback: (_event: { matches: boolean }) => void) => { listener = callback },
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }))

    render(<EmptyState title="No workflows found" description="Create a workflow to get started." />)
    expect(screen.getByRole("heading", { name: "No workflows found" })).toBeTruthy()

    act(() => listener?.({ matches: false }))
    act(() => listener?.({ matches: true }))

    expect(screen.getByRole("heading", { name: "No workflows found" })).toBeTruthy()
    expect(screen.getByText("Create a workflow to get started.")).toBeTruthy()
    const enter = document.querySelector("[data-empty-enter]") as HTMLElement
    expect(enter.style.opacity).toBe("")
    expect(enter.style.transform).toBe("")
})

it("renders when matchMedia is unavailable", () => {
    vi.stubGlobal("matchMedia", undefined)

    render(<EmptyState title="No workflows found" description="Create a workflow to get started." />)

    expect(screen.getByRole("heading", { name: "No workflows found" })).toBeTruthy()
})
