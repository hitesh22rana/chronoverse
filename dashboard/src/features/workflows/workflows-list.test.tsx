// @vitest-environment jsdom
/**
 * Mounted list tests use real filters and queries with mocked transport,
 * navigation and toast boundaries. Navigation updates a subscribed URL store.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import {
    act,
    cleanup,
    fireEvent,
    render,
    screen,
    waitFor,
    within,
} from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { useSyncExternalStore } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import type { Workflow, WorkflowsResponse } from "./types"
import { Workflows } from "./workflows"

const mocks = vi.hoisted(() => {
    const searchStore = {
        value: "",
        listeners: new Set<() => void>(),
        get: () => searchStore.value,
        subscribe: (listener: () => void) => {
            searchStore.listeners.add(listener)
            return () => {
                searchStore.listeners.delete(listener)
            }
        },
        set: (next: string) => {
            searchStore.value = next
            searchStore.listeners.forEach((listener) => listener())
        },
    }

    return {
        searchStore,
        pathname: "/",
        push: vi.fn(),
        back: vi.fn(),
        replace: vi.fn(),
        fetchApi: vi.fn(),
        fetchApiJson: vi.fn(),
        toast: { error: vi.fn(), success: vi.fn(), warning: vi.fn() },
        list: null as unknown,
        listError: null as null | Error,
        holdList: false,
        releaseList: null as null | (() => void),
    }
})

vi.mock("next/navigation", () => ({
    usePathname: () => mocks.pathname,
    useRouter: () => ({ push: mocks.push, back: mocks.back, replace: mocks.replace }),
    useSearchParams: () => {
        // Subscribing here is what makes `router.push` re-render the list, the
        // same way a real navigation hands the page new search params.
        useSyncExternalStore(mocks.searchStore.subscribe, mocks.searchStore.get, mocks.searchStore.get)
        return new URLSearchParams(mocks.searchStore.value)
    },
}))

vi.mock("sonner", () => ({ toast: mocks.toast, Toaster: () => null }))

vi.mock("@/lib/api/client", () => ({
    fetchApi: mocks.fetchApi,
    fetchApiJson: mocks.fetchApiJson,
    createIdempotencyKey: () => "idempotency-key",
}))

const workflow = (overrides: Partial<Workflow> = {}): Workflow => ({
    id: "w1",
    name: "Nightly container",
    kind: "CONTAINER",
    payload: JSON.stringify({ image: "alpine:latest" }),
    build_status: "COMPLETED",
    interval: 15,
    max_consecutive_job_failures_allowed: 3,
    log_retention: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    ...overrides,
})

const heartbeat = workflow({ id: "w2", name: "API heartbeat", kind: "HEARTBEAT" })

function renderList(search = "") {
    mocks.searchStore.set(search)
    const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    })
    const user = userEvent.setup()
    const view = render(
        <QueryClientProvider client={queryClient}>
            <Workflows />
        </QueryClientProvider>,
    )
    return { ...view, user, queryClient }
}

const listRequests = () => mocks.fetchApiJson.mock.calls.map((call) => String(call[0]))
const lastListRequest = () => listRequests().at(-1)
const lastPush = () => mocks.push.mock.calls.at(-1)?.[0] as string

/**
 * A router that loses the first search navigation, the way a competing
 * transition commits first and leaves the pushed update without an address.
 */
function loseOneSearchPush() {
    let lost = false
    mocks.push.mockImplementation((url: string) => {
        if (!lost && url.includes("query=")) {
            lost = true
            return
        }
        mocks.searchStore.set(url.replace(/^[?]/, ""))
    })
}

/** Drop consecutive search navigations. */
function loseEverySearchPush() {
    mocks.push.mockImplementation((url: string) => {
        if (url.includes("query=")) return
        mocks.searchStore.set(url.replace(/^[?]/, ""))
    })
}

/**
 * A router that keeps every navigation in flight, the way a slow search-param
 * round trip does: nothing reaches the address until `commitHeldPush` runs.
 */
function holdEveryPush() {
    const held: string[] = []
    mocks.push.mockImplementation((url: string) => {
        held.push(url)
    })
    return held
}

/** Deliver a previously held navigation to the address. */
async function commitHeldPush(held: string[], index: number) {
    await act(async () => {
        mocks.searchStore.set(held[index].replace(/^[?]/, ""))
    })
}

const searchBox = () => screen.getByPlaceholderText("Search workflows...(Ctrl+F)") as HTMLInputElement
const clearSearch = () => screen.queryByRole("button", { name: "Clear search and filters" })
/** Exact-name lookup would miss the active-filter badge inside the trigger. */
const filterButton = () => screen.getByRole("button", { name: /^Filters/ })
const refreshButton = () => screen.getByRole("button", { name: "Refresh" })
const nextPageButton = () => screen.getByRole("button", { name: "Next page" })
const previousPageButton = () => screen.getByRole("button", { name: "Previous page" })
const applyButton = () => screen.getByRole("button", { name: "Apply Filters" })
const minInput = () => screen.getByPlaceholderText("Min") as HTMLInputElement
const maxInput = () => screen.getByPlaceholderText("Max") as HTMLInputElement
const statusSelect = () => screen.getAllByRole("combobox")[0]
const kindSelect = () => screen.getAllByRole("combobox")[1]

/** The search box debounces for 500ms, so the wait has to outlast it. */
const afterDebounce = { timeout: 5000 } as const

/** These races wait out a debounce around mounted interactions. */
const slowRace = 20_000

async function openFilters(user: ReturnType<typeof userEvent.setup>) {
    await user.click(filterButton())
    return screen.getByText("Filter by")
}

/** DOM methods missing from jsdom. */
const pointerCaptureMembers = [
    "hasPointerCapture",
    "setPointerCapture",
    "releasePointerCapture",
    "scrollIntoView",
] as const

/** Restore the original DOM methods after each test. */
const originalPointerCaptureDescriptors = pointerCaptureMembers.map((member) =>
    Object.getOwnPropertyDescriptor(Element.prototype, member)
)

function installDomStubs() {
    if (!("ResizeObserver" in globalThis)) {
        class ResizeObserverStub {
            observe() {}
            unobserve() {}
            disconnect() {}
        }
        vi.stubGlobal("ResizeObserver", ResizeObserverStub)
    }
    if (!Element.prototype.hasPointerCapture) {
        Element.prototype.hasPointerCapture = () => false
        Element.prototype.setPointerCapture = () => {}
        Element.prototype.releasePointerCapture = () => {}
        Element.prototype.scrollIntoView = () => {}
    }
    if (!window.matchMedia) {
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
    }
}

function restoreDomStubs() {
    pointerCaptureMembers.forEach((member, index) => {
        const original = originalPointerCaptureDescriptors[index]
        if (original) {
            Object.defineProperty(Element.prototype, member, original)
        } else {
            Reflect.deleteProperty(Element.prototype, member)
        }
    })
}

beforeEach(() => {
    mocks.pathname = "/"
    mocks.list = { workflows: [workflow(), heartbeat] } as WorkflowsResponse
    mocks.listError = null
    mocks.holdList = false
    mocks.releaseList = null
    mocks.searchStore.set("")

    mocks.push.mockClear()
    mocks.back.mockClear()
    mocks.replace.mockClear()
    mocks.toast.error.mockClear()
    mocks.toast.success.mockClear()
    mocks.toast.warning.mockClear()

    // `router.push` writes the address, which the mocked search params re-read.
    mocks.push.mockImplementation((url: string) => {
        mocks.searchStore.set(url.replace(/^[?]/, ""))
    })
    mocks.fetchApiJson.mockReset().mockImplementation(async () => {
        if (mocks.holdList) {
            await new Promise<void>((resolve) => {
                mocks.releaseList = resolve
            })
        }
        if (mocks.listError) throw mocks.listError
        return mocks.list
    })
    installDomStubs()
})

afterEach(() => {
    cleanup()
    vi.useRealTimers()
    vi.unstubAllGlobals()
    restoreDomStubs()
})

it("lists what the unfiltered request returned", async () => {
    renderList()

    expect(await screen.findByText("Nightly container")).toBeTruthy()
    expect(screen.getByText("API heartbeat")).toBeTruthy()
    expect(lastListRequest()).toBe("/workflows")
    expect(searchBox()).toHaveProperty("value", "")
    // Nothing is being searched or filtered, so there is nothing to clear.
    expect(clearSearch()).toBeNull()
    expect(refreshButton()).toHaveProperty("disabled", false)
    expect(previousPageButton()).toHaveProperty("disabled", true)
    expect(nextPageButton()).toHaveProperty("disabled", true)
})

it("skips the card entrance when the reader prefers reduced motion", async () => {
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
    renderList()

    expect(await screen.findByText("Nightly container")).toBeTruthy()
})

it("badges a terminated workflow and marks whether each card retains logs", async () => {
    mocks.list = {
        workflows: [
            workflow({ terminated_at: "2026-01-03T00:00:00Z" }),
            workflow({ id: "w2", name: "API heartbeat", kind: "HEARTBEAT", log_retention: false }),
        ],
    } as WorkflowsResponse
    renderList()

    expect(await screen.findByText("Nightly container")).toBeTruthy()
    const containerCard = within(screen.getByRole("link", { name: /Nightly container/ }))
    const heartbeatCard = within(screen.getByRole("link", { name: /API heartbeat/ }))
    // The lifecycle drives the badge, not the stale build status.
    expect(containerCard.getByText("Terminated")).toBeTruthy()
    expect(containerCard.getByText("Logs retained")).toBeTruthy()
    expect(heartbeatCard.getByText("Active")).toBeTruthy()
    expect(heartbeatCard.getByText("Logs not retained")).toBeTruthy()
})

it("holds refresh back while the first list request is in flight", async () => {
    mocks.holdList = true
    renderList()

    await waitFor(() => expect(refreshButton()).toHaveProperty("disabled", true))
    expect(refreshButton().querySelector("svg")?.getAttribute("class")).toContain("animate-spin")
    // A skeleton stands in for the rows, but every control is already usable.
    expect(document.querySelectorAll("[data-slot=skeleton]").length).toBeGreaterThan(0)
    expect(screen.queryByText("Nightly container")).toBeNull()

    await act(async () => {
        mocks.releaseList?.()
    })

    expect(await screen.findByText("Nightly container")).toBeTruthy()
    await waitFor(() => expect(refreshButton()).toHaveProperty("disabled", false))
    expect(refreshButton().querySelector("svg")?.getAttribute("class")).not.toContain("animate-spin")
})

it("waits for the search debounce before asking for the typed query", async () => {
    renderList()
    await screen.findByText("Nightly container")
    const requestsBeforeTyping = listRequests().length

    // One synchronous change, so the assertions below run immediately instead of
    // racing the 500ms debounce on however slow the runner happens to be.
    fireEvent.change(searchBox(), { target: { value: "nightly" } })

    // The text is local until the debounce elapses, so nothing is requested.
    expect(searchBox()).toHaveProperty("value", "nightly")
    expect(mocks.push).not.toHaveBeenCalled()
    expect(clearSearch()).toBeTruthy()

    await waitFor(() => expect(lastPush()).toBe("?query=nightly"), afterDebounce)

    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=nightly"))
    expect(listRequests().length).toBeGreaterThan(requestsBeforeTyping)
})

it("does not re-request when the debounce fires without a change", async () => {
    // No user interaction here, so fake timers make the two debounce periods
    // exact instead of depending on wall-clock time.
    vi.useFakeTimers({ shouldAdvanceTime: true })
    renderList("query=nightly")
    await waitFor(() => expect(searchBox()).toHaveProperty("value", "nightly"))
    const requestsBefore = listRequests().length

    // Two full debounce periods: the input already matches the applied query.
    await act(async () => {
        await vi.advanceTimersByTimeAsync(1_000)
    })

    expect(mocks.push).not.toHaveBeenCalled()
    expect(listRequests()).toHaveLength(requestsBefore)
})

it("clears the search text and the applied query from the search box", async () => {
    const { user } = renderList("query=nightly&status=FAILED")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=nightly&build_status=FAILED"))
    expect(searchBox()).toHaveProperty("value", "nightly")
    expect(clearSearch()).toBeTruthy()

    await user.click(clearSearch()!)

    // The clear affordance exists because a query is applied; clearing drops the
    // query and leaves the status filter alone.
    await waitFor(() => expect(lastPush()).toBe("?status=FAILED"))
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?build_status=FAILED"))
    expect(searchBox()).toHaveProperty("value", "")
    // A filter is still applied, so the affordance stays.
    expect(clearSearch()).toBeTruthy()
})

it("keeps the clear affordance for an active filter with no search text", async () => {
    const { user } = renderList("status=FAILED")
    await waitFor(() => expect(within(filterButton()).getByText("1")).toBeTruthy())
    expect(searchBox()).toHaveProperty("value", "")

    await user.click(clearSearch()!)

    // There is no query to drop, so only the search term leaves the address and
    // the applied status filter survives.
    await waitFor(() => expect(lastPush()).toBe("?status=FAILED"))
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?build_status=FAILED"))
    expect(searchBox()).toHaveProperty("value", "")
})

it("keeps a pending filter out of the request until Apply", async () => {
    const { user } = renderList()
    await screen.findByText("Nightly container")

    await openFilters(user)
    expect(screen.queryByRole("button", { name: /Clear all/ })).toBeNull()
    expect(within(filterButton()).queryByText("1")).toBeNull()
    // A reopened popover starts from the applied filters, which are none here.
    expect(statusSelect().textContent).toBe("All statuses")
    expect(kindSelect().textContent).toBe("All kinds")

    await user.click(statusSelect())
    await user.click(await screen.findByRole("option", { name: "Failed" }))
    await user.click(kindSelect())
    await user.click(await screen.findByRole("option", { name: "Container" }))

    // Picking values changes nothing about the request the list has issued.
    expect(mocks.push).not.toHaveBeenCalled()
    expect(lastListRequest()).toBe("/workflows")

    await user.click(applyButton())

    await waitFor(() => expect(lastPush()).toBe("?status=FAILED&kind=CONTAINER"))
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?build_status=FAILED&kind=CONTAINER"))
    // Applying closes the popover, so the picks are no longer on screen.
    await waitFor(() => expect(screen.queryByText("Filter by")).toBeNull())
    expect(within(filterButton()).getByText("2")).toBeTruthy()
})

it("resends the list unfiltered when the selects go back to their unset choices", async () => {
    const { user } = renderList("status=FAILED&kind=CONTAINER")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?build_status=FAILED&kind=CONTAINER"))

    await openFilters(user)
    await user.click(kindSelect())
    await user.click(await screen.findByRole("option", { name: "All kinds" }))
    await user.click(applyButton())

    await waitFor(() => expect(lastPush()).toBe("?status=FAILED"))
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?build_status=FAILED"))
    expect(within(filterButton()).getByText("1")).toBeTruthy()

    await openFilters(user)
    await user.click(statusSelect())
    await user.click(await screen.findByRole("option", { name: "All statuses" }))
    await user.click(applyButton())

    await waitFor(() => expect(lastPush()).toBe("?"))
    await waitFor(() => expect(lastListRequest()).toBe("/workflows"))
    expect(within(filterButton()).queryByText("1")).toBeNull()
})

it("reseeds the filter popover from the applied filters and drops abandoned edits", async () => {
    const { user } = renderList("status=FAILED&kind=HEARTBEAT")
    await waitFor(() => expect(within(filterButton()).getByText("2")).toBeTruthy())

    await openFilters(user)
    expect(statusSelect().textContent).toBe("Failed")
    expect(kindSelect().textContent).toBe("Heartbeat")

    // Reopening after abandoning an edit must not resurrect the abandoned pick.
    await user.click(statusSelect())
    await user.click(await screen.findByRole("option", { name: "Queued" }))
    await user.keyboard("{Escape}")
    await openFilters(user)

    expect(statusSelect().textContent).toBe("Failed")
    expect(kindSelect().textContent).toBe("Heartbeat")
    expect(mocks.push).not.toHaveBeenCalled()
})

it("refuses to apply an interval range whose maximum is below its minimum", async () => {
    const { user } = renderList()
    await screen.findByText("Nightly container")

    await openFilters(user)
    fireEvent.change(minInput(), { target: { value: "60" } })
    fireEvent.change(maxInput(), { target: { value: "5" } })

    const rangeError = await screen.findByRole("alert")
    expect(rangeError.textContent).toBe("Maximum must be greater than or equal to minimum.")
    expect(minInput().getAttribute("aria-invalid")).toBe("true")
    expect(maxInput().getAttribute("aria-invalid")).toBe("true")
    expect(minInput().getAttribute("aria-describedby")).toBe("workflow-interval-error")
    expect(maxInput().getAttribute("aria-describedby")).toBe("workflow-interval-error")
    expect(applyButton()).toHaveProperty("disabled", true)

    await user.click(applyButton())
    expect(mocks.push).not.toHaveBeenCalled()

    // A minimum on its own is a bound, not a range, so it applies right away.
    fireEvent.change(minInput(), { target: { value: "5" } })
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull())
    expect(minInput().getAttribute("aria-invalid")).toBe("false")
    expect(maxInput().getAttribute("aria-invalid")).toBe("false")
    expect(minInput().getAttribute("aria-describedby")).toBeNull()
    expect(maxInput().getAttribute("aria-describedby")).toBeNull()
    expect(applyButton()).toHaveProperty("disabled", false)
})

it("accepts a closed interval range and drops bounds outside the allowed minutes", async () => {
    const { user } = renderList()
    await screen.findByText("Nightly container")

    await openFilters(user)
    fireEvent.change(minInput(), { target: { value: "5" } })
    fireEvent.change(maxInput(), { target: { value: "5" } })
    expect(screen.queryByRole("alert")).toBeNull()
    expect(applyButton()).toHaveProperty("disabled", false)

    // Zero, 10081 and a non-numeric bound are all unusable, so each field keeps
    // the last value it could accept instead of forwarding it.
    fireEvent.change(minInput(), { target: { value: "0" } })
    fireEvent.change(maxInput(), { target: { value: "10081" } })
    expect(minInput()).toHaveProperty("value", "5")
    expect(maxInput()).toHaveProperty("value", "5")

    // An emptied bound is a removal, which is applied.
    fireEvent.change(maxInput(), { target: { value: "" } })
    expect(maxInput()).toHaveProperty("value", "")

    await user.click(applyButton())

    await waitFor(() => expect(lastPush()).toBe("?interval_min=5"))
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?interval_min=5"))
    expect(within(filterButton()).getByText("1")).toBeTruthy()
})

it("blocks the keys that cannot type an interval bound", async () => {
    const { user } = renderList()
    await screen.findByText("Nightly container")
    await openFilters(user)
    expect(minInput()).toHaveProperty("value", "")

    // A number input answers "e" with scientific notation, so it is refused.
    expect(fireEvent.keyDown(minInput(), { key: "e" })).toBe(false)
    expect(fireEvent.keyDown(minInput(), { key: "-" })).toBe(false)
    expect(fireEvent.keyDown(maxInput(), { key: "." })).toBe(false)
    // A digit is left to the input on either bound.
    expect(fireEvent.keyDown(minInput(), { key: "5" })).toBe(true)
    expect(fireEvent.keyDown(maxInput(), { key: "5" })).toBe(true)

    await user.type(minInput(), "5")
    expect(minInput()).toHaveProperty("value", "5")
})

it("applies a rebuilt interval range over the previous one", async () => {
    const { user } = renderList("interval_min=5&interval_max=60")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?interval_min=5&interval_max=60"))
    expect(within(filterButton()).getByText("2")).toBeTruthy()

    await openFilters(user)
    expect(minInput()).toHaveProperty("value", "5")
    expect(maxInput()).toHaveProperty("value", "60")

    fireEvent.change(minInput(), { target: { value: "15" } })
    fireEvent.change(maxInput(), { target: { value: "" } })
    await user.click(applyButton())

    await waitFor(() => expect(lastPush()).toBe("?interval_min=15"))
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?interval_min=15"))
    expect(within(filterButton()).getByText("1")).toBeTruthy()
})

it("clears every applied filter but keeps the search text", async () => {
    const { user } = renderList("query=nightly&status=FAILED&kind=CONTAINER&interval_min=5")
    await waitFor(() => expect(within(filterButton()).getByText("3")).toBeTruthy())

    await openFilters(user)
    expect(minInput()).toHaveProperty("value", "5")
    expect(maxInput()).toHaveProperty("value", "")

    await user.click(screen.getByRole("button", { name: /Clear all/ }))

    await waitFor(() => expect(lastPush()).toBe("?query=nightly"))
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=nightly"))
    // Clearing drops the pending inputs too and closes the popover.
    await waitFor(() => expect(screen.queryByText("Filter by")).toBeNull())
    expect(within(filterButton()).queryByText("1")).toBeNull()
    expect(clearSearch()).toBeTruthy()

    // A fresh popover starts empty rather than showing the abandoned bounds.
    await openFilters(user)
    expect(minInput()).toHaveProperty("value", "")
})

it("re-requests the list on demand and keeps refresh disabled while one is in flight", async () => {
    const { user } = renderList()
    await screen.findByText("Nightly container")
    await waitFor(() => expect(refreshButton()).toHaveProperty("disabled", false))
    const requestsBefore = listRequests().length

    mocks.holdList = true
    await user.click(refreshButton())

    await waitFor(() => expect(refreshButton()).toHaveProperty("disabled", true))
    expect(refreshButton().querySelector("svg")?.getAttribute("class")).toContain("animate-spin")
    expect(listRequests()).toHaveLength(requestsBefore + 1)

    // A disabled control cannot queue a second request behind the pending one.
    await user.click(refreshButton())
    expect(refreshButton()).toHaveProperty("disabled", true)
    expect(listRequests()).toHaveLength(requestsBefore + 1)

    await act(async () => {
        mocks.releaseList?.()
    })

    await waitFor(() => expect(refreshButton()).toHaveProperty("disabled", false))
})

it("walks the cursor forward and back", async () => {
    mocks.list = { workflows: [workflow()], cursor: "cursor-2" }
    const { user } = renderList()
    await screen.findByText("Nightly container")
    expect(nextPageButton()).toHaveProperty("disabled", false)

    await user.click(nextPageButton())

    await waitFor(() => expect(lastPush()).toBe("?cursor=cursor-2"))
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?cursor=cursor-2"))
    await waitFor(() => expect(previousPageButton()).toHaveProperty("disabled", false))

    await user.click(previousPageButton())

    expect(mocks.back).toHaveBeenCalledTimes(1)
})

it("returns to the first page when a paginated list is searched", async () => {
    mocks.list = { workflows: [workflow()], cursor: "cursor-3" }
    const { user } = renderList("cursor=cursor-2")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?cursor=cursor-2"))
    expect(previousPageButton()).toHaveProperty("disabled", false)

    await user.type(searchBox(), "nightly")

    await waitFor(() => expect(lastPush()).toBe("?query=nightly"), afterDebounce)
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=nightly"))
})

it("tells an emptied filtered list apart from one that never had workflows", async () => {
    mocks.list = { workflows: [] }
    renderList("status=FAILED")

    expect(await screen.findByText("No workflows found")).toBeTruthy()
    expect(screen.getByText("Try adjusting your search query or filters")).toBeTruthy()
    // The controls stay usable so the user can undo the filter that emptied it.
    expect(refreshButton()).toBeTruthy()
    expect(within(filterButton()).getByText("1")).toBeTruthy()

    cleanup()
    mocks.list = { workflows: [] }
    renderList()

    expect(await screen.findByText("No workflows found")).toBeTruthy()
    expect(screen.getByText("Create your first workflow to get started")).toBeTruthy()
})

it("reports a failed list load without losing the controls", async () => {
    mocks.listError = new Error("failed to fetch workflows: offline")
    renderList()

    await waitFor(() =>
        expect(mocks.toast.error).toHaveBeenCalledWith("failed to fetch workflows: offline"),
    )
    expect(await screen.findByText("No workflows found")).toBeTruthy()
    expect(refreshButton()).toBeTruthy()
    expect(filterButton()).toBeTruthy()
    expect(searchBox()).toHaveProperty("value", "")
})

it("takes focus with the find shortcut and gives it up on escape", async () => {
    renderList()
    await screen.findByText("Nightly container")
    expect(document.activeElement).toBe(document.body)

    // The browser's own find shortcut must not open on top of the app search.
    expect(fireEvent.keyDown(window, { key: "f", ctrlKey: true })).toBe(false)

    await waitFor(() => expect(document.activeElement).toBe(searchBox()))

    fireEvent.keyDown(window, { key: "Escape" })

    expect(document.activeElement).toBe(document.body)

    // Escape is inert once the search box has given the focus back.
    fireEvent.keyDown(window, { key: "Escape" })

    expect(document.activeElement).toBe(document.body)
})

it("synchronizes navigation queries without overwriting them with a stale draft", async () => {
    const { user } = renderList()
    await screen.findByText("Nightly container")
    await user.type(searchBox(), "local")
    await waitFor(() => expect(lastPush()).toBe("?query=local"), afterDebounce)
    await act(async () => { mocks.searchStore.set("query=fromlink&status=FAILED") })
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=fromlink&build_status=FAILED"))
    expect(searchBox()).toHaveProperty("value", "fromlink")
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 600)) })
    expect(mocks.push).toHaveBeenCalledTimes(1)
    await user.clear(searchBox())
    await user.type(searchBox(), "new")
    await waitFor(() => expect(lastPush()).toBe("?query=new&status=FAILED"), afterDebounce)
})
it("cancels a pending search when navigation clears the query", async () => {
    const { user } = renderList("query=original")
    await screen.findByText("Nightly container")
    await user.clear(searchBox())
    await user.type(searchBox(), "pending")
    await act(async () => { mocks.searchStore.set("status=FAILED") })
    expect(searchBox()).toHaveProperty("value", "")
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 600)) })
    expect(mocks.push).not.toHaveBeenCalled()
    expect(lastListRequest()).toBe("/workflows?build_status=FAILED")
})

it("preserves newer typing when an earlier search navigation is acknowledged", async () => {
    const { user } = renderList()
    await screen.findByText("Nightly container")
    mocks.push.mockImplementation(() => {})
    await user.type(searchBox(), "alpha")
    await waitFor(() => expect(lastPush()).toBe("?query=alpha"), afterDebounce)
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 600)) })
    expect(mocks.push).toHaveBeenCalledTimes(1)
    await user.type(searchBox(), "beta")
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 600)) })
    expect(mocks.push).toHaveBeenCalledTimes(1)
    await act(async () => { mocks.searchStore.set("query=alpha") })
    expect(searchBox()).toHaveProperty("value", "alphabeta")
    await waitFor(() => expect(lastPush()).toBe("?query=alphabeta"), afterDebounce)
})

it("keeps searching when a filter apply wins the race with a search navigation", async () => {
    const { user } = renderList()
    await screen.findByText("Nightly container")
    loseOneSearchPush()

    await user.type(searchBox(), "alpha")
    await waitFor(() => expect(lastPush()).toBe("?query=alpha"), afterDebounce)
    // The lost navigation leaves the query in the box only.
    expect(searchBox()).toHaveProperty("value", "alpha")
    expect(lastListRequest()).toBe("/workflows")

    await openFilters(user)
    await user.click(statusSelect())
    await user.click(await screen.findByRole("option", { name: "Failed" }))
    await user.click(applyButton())

    // The competing navigation commits an address without the query.
    await waitFor(() => expect(mocks.searchStore.get()).toBe("status=FAILED"))

    await user.type(searchBox(), "beta")

    // Search is not stranded by the lost navigation: the text in the box is
    // requested again, now on top of the filter that won the race.
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=alphabeta&build_status=FAILED"), afterDebounce)
    expect(lastPush()).toBe("?status=FAILED&query=alphabeta")
    expect(searchBox()).toHaveProperty("value", "alphabeta")
}, slowRace)

it("keeps the clear control mounted while a search transition completes", async () => {
    const { user } = renderList("status=FAILED")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?build_status=FAILED"))
    loseOneSearchPush()
    const clear = clearSearch()!
    await user.pointer({ target: clear, keys: "[MouseLeft>]" })
    fireEvent.change(searchBox(), { target: { value: "alpha" } })
    await waitFor(() => expect(lastPush()).toBe("?status=FAILED&query=alpha"), afterDebounce)
    expect(clearSearch()).toBe(clear)
    await user.pointer({ target: clear, keys: "[/MouseLeft]" })
    await waitFor(() => expect(searchBox()).toHaveProperty("value", ""))
})

it("asks once for a clear whose navigation has not reached the address yet", async () => {
    const { user } = renderList("query=alpha")
    await screen.findByText("Nightly container")
    const held = holdEveryPush()

    await user.click(clearSearch()!)
    expect(searchBox()).toHaveProperty("value", "")
    // The clear owns the navigation it pushed, so the debounce stays quiet.
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 600)) })
    expect(held).toEqual(["?"])

    await commitHeldPush(held, 0)
    await waitFor(() => expect(lastListRequest()).toBe("/workflows"))
    expect(searchBox()).toHaveProperty("value", "")

    // Typing still reaches the address once the clear has been acknowledged.
    await user.type(searchBox(), "beta")
    await waitFor(() => expect(held).toEqual(["?", "?query=beta"]), afterDebounce)
    await commitHeldPush(held, 1)
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=beta"))
}, slowRace)

it("retries a clear that the address never acknowledged", async () => {
    // Nothing reaches the address, so only the recovery pause can re-ask.
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const held = holdEveryPush()
    renderList("query=alpha")
    await waitFor(() => expect(searchBox()).toHaveProperty("value", "alpha"))

    fireEvent.click(clearSearch()!)
    expect(held).toEqual(["?"])
    expect(searchBox()).toHaveProperty("value", "")

    // Well past the debounce: the clear is not asked for twice up front.
    await act(async () => { await vi.advanceTimersByTimeAsync(5_200) })
    expect(held).toEqual(["?"])

    // Past the recovery pause, the debounce restarts and asks once more.
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
    expect(held).toEqual(["?", "?"])

    await commitHeldPush(held, 1)
    await waitFor(() => expect(lastListRequest()).toBe("/workflows"))
    expect(searchBox()).toHaveProperty("value", "")
}, slowRace)

it("keeps searching when the clear affordance discards a lost navigation", async () => {
    const { user } = renderList("status=FAILED")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?build_status=FAILED"))
    loseOneSearchPush()

    await user.type(searchBox(), "alpha")
    await waitFor(() => expect(lastPush()).toBe("?status=FAILED&query=alpha"), afterDebounce)
    expect(mocks.searchStore.get()).toBe("status=FAILED")

    await user.click(clearSearch()!)

    await waitFor(() => expect(searchBox()).toHaveProperty("value", ""))
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 600)) })
    // Clearing asks for the same address once and then goes quiet.
    expect(mocks.push).toHaveBeenCalledTimes(2)
    expect(lastPush()).toBe("?status=FAILED")

    await user.type(searchBox(), "beta")

    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=beta&build_status=FAILED"), afterDebounce)
    expect(lastPush()).toBe("?status=FAILED&query=beta")
}, slowRace)

it("keeps searching when an external navigation lands without the pushed query", async () => {
    const { user } = renderList()
    await screen.findByText("Nightly container")
    loseOneSearchPush()

    await user.type(searchBox(), "alpha")
    await waitFor(() => expect(lastPush()).toBe("?query=alpha"), afterDebounce)
    await act(async () => { mocks.searchStore.set("status=FAILED") })
    expect(searchBox()).toHaveProperty("value", "alpha")

    await user.type(searchBox(), "beta")

    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=alphabeta&build_status=FAILED"), afterDebounce)
    expect(lastPush()).toBe("?status=FAILED&query=alphabeta")
}, slowRace)

it("gives up an unacknowledged search so newer typing can still be requested", async () => {
    // No navigation follows the lost push here, so the only way out is the
    // pause after which the component stops waiting for that address.
    vi.useFakeTimers({ shouldAdvanceTime: true })
    loseOneSearchPush()
    renderList()
    await waitFor(() => expect(searchBox()).toHaveProperty("value", ""))

    fireEvent.change(searchBox(), { target: { value: "alpha" } })
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
    expect(lastPush()).toBe("?query=alpha")
    expect(mocks.searchStore.get()).toBe("")

    fireEvent.change(searchBox(), { target: { value: "alphabeta" } })
    // Past the pause, then past the debounce it restarts.
    await act(async () => { await vi.advanceTimersByTimeAsync(5_200) })
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })

    expect(lastPush()).toBe("?query=alphabeta")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=alphabeta"))
    expect(searchBox()).toHaveProperty("value", "alphabeta")
})

it("preserves newer typing when a delayed search arrives after recovery", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    loseOneSearchPush()
    renderList()
    await waitFor(() => expect(searchBox()).toHaveProperty("value", ""))
    fireEvent.change(searchBox(), { target: { value: "alpha" } })
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
    expect(lastPush()).toBe("?query=alpha")
    fireEvent.change(searchBox(), { target: { value: "alphabeta" } })
    await act(async () => { await vi.advanceTimersByTimeAsync(5_050) })
    expect(mocks.push).toHaveBeenCalledTimes(1)
    expect(lastPush()).toBe("?query=alpha")
    act(() => mocks.searchStore.set("query=alpha"))
    expect(searchBox()).toHaveProperty("value", "alphabeta")
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
    expect(lastPush()).toBe("?query=alphabeta")
    expect(searchBox()).toHaveProperty("value", "alphabeta")
})

it("retries a dropped search after the user stops typing", async () => {
    // Recover without another keystroke or navigation.
    vi.useFakeTimers({ shouldAdvanceTime: true })
    loseOneSearchPush()
    renderList()
    await waitFor(() => expect(searchBox()).toHaveProperty("value", ""))

    fireEvent.change(searchBox(), { target: { value: "alpha" } })
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
    expect(mocks.push).toHaveBeenCalledTimes(1)
    expect(mocks.searchStore.get()).toBe("")

    // Typing stops here; the box and the list must not stay mismatched.
    await act(async () => { await vi.advanceTimersByTimeAsync(5_200) })
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })

    expect(mocks.push).toHaveBeenCalledTimes(2)
    expect(lastPush()).toBe("?query=alpha")
    await waitFor(() => expect(lastListRequest()).toBe("/workflows?query=alpha"))
    expect(searchBox()).toHaveProperty("value", "alpha")
})

it("retries again when the retry is dropped too", async () => {
    // Each dropped retry must remain eligible for recovery.
    vi.useFakeTimers({ shouldAdvanceTime: true })
    loseEverySearchPush()
    renderList()
    await waitFor(() => expect(searchBox()).toHaveProperty("value", ""))

    fireEvent.change(searchBox(), { target: { value: "alpha" } })
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
    expect(mocks.push).toHaveBeenCalledTimes(1)

    for (const attempt of [2, 3]) {
        await act(async () => { await vi.advanceTimersByTimeAsync(5_200) })
        await act(async () => { await vi.advanceTimersByTimeAsync(600) })
        expect(mocks.push).toHaveBeenCalledTimes(attempt)
        expect(lastPush()).toBe("?query=alpha")
    }

    expect(searchBox()).toHaveProperty("value", "alpha")
})
