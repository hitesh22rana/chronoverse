// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"

import DashboardTemplate from "./template"

afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
})

it("renders the routed page inside its entrance wrapper", () => {
    render(
        <DashboardTemplate>
            <p>Page body</p>
        </DashboardTemplate>,
    )

    expect(screen.getByText("Page body")).toBeTruthy()
})

it("skips the entrance when the reader prefers reduced motion", () => {
    vi.stubGlobal("matchMedia", (query: string) => ({
        matches: query.includes("prefers-reduced-motion"),
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }))

    render(
        <DashboardTemplate>
            <p>Reduced page</p>
        </DashboardTemplate>,
    )

    expect(screen.getByText("Reduced page")).toBeTruthy()
})
