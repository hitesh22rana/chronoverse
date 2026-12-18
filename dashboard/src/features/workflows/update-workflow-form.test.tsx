// @vitest-environment jsdom
/**
 * Mounted tests for the workflow edit dialog: opening-fetch gating and the
 * initialization latch that must never overwrite dirty inputs.
 *
 * Boundaries only: the transport (`@/lib/api/client`), the Next.js navigation
 * hooks, and `sonner`. The dialog, react-hook-form, zod validation, react-query
 * and the Radix primitives all run for real, so the assertions are about what a
 * user can see and edit, and about the PUT the form actually sends.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import type { Workflow } from "./types"
import { UpdateWorkflowDialog } from "./update-workflow-dialog"

const mocks = vi.hoisted(() => ({
    fetchApi: vi.fn(),
    fetchApiJson: vi.fn(),
    toast: { error: vi.fn(), success: vi.fn(), warning: vi.fn() },
    push: vi.fn(),
    replace: vi.fn(),
    workflow: null as unknown,
    updateCalls: [] as { url: string, init: RequestInit | undefined }[],
    holdUpdates: false,
    releaseUpdate: null as null | (() => void),
}))

vi.mock("next/navigation", () => ({
    useRouter: () => ({ push: mocks.push, replace: mocks.replace }),
    usePathname: () => "/workflows/w1",
    useSearchParams: () => new URLSearchParams(),
}))

vi.mock("sonner", () => ({ toast: mocks.toast, Toaster: () => null }))

vi.mock("@/lib/api/client", () => ({
    fetchApi: mocks.fetchApi,
    fetchApiJson: mocks.fetchApiJson,
    createIdempotencyKey: () => "idempotency-key",
}))

const containerWorkflow = (overrides: Partial<Workflow> = {}): Workflow => ({
    id: "w1",
    name: "Nightly container",
    kind: "CONTAINER",
    payload: JSON.stringify({
        image: "alpine:latest",
        cmd: ["sh", "-c", "echo hi"],
        env: { MODE: "prod" },
        timeout: "30s",
    }),
    build_status: "COMPLETED",
    cron_expression: "*/15 * * * *",
    timezone: "UTC",
    max_consecutive_job_failures_allowed: 3,
    log_retention: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    ...overrides,
})

const heartbeatWorkflow = (overrides: Partial<Workflow> = {}): Workflow => ({
    id: "w1",
    name: "API heartbeat",
    kind: "HEARTBEAT",
    payload: JSON.stringify({
        endpoint: "https://example.com/health",
        expected_status_code: 204,
        headers: { "X-Token": "secret" },
        timeout: "10s",
    }),
    build_status: "COMPLETED",
    cron_expression: "*/5 * * * *",
    timezone: "America/New_York",
    max_consecutive_job_failures_allowed: 4,
    log_retention: false,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    ...overrides,
})

function renderDialog(options: { workflowId?: string, seed?: Workflow } = {}) {
    const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    })
    if (options.seed) {
        // Warm but stale cache, as when the workflow list loaded this row more
        // than the detail query freshness window ago.
        queryClient.setQueryData(["workflow", options.workflowId ?? "w1"], options.seed, {
            updatedAt: Date.now() - 60_000,
        })
    }
    const onOpenChange = vi.fn()
    const view = render(
        <QueryClientProvider client={queryClient}>
            <UpdateWorkflowDialog workflowId={options.workflowId ?? "w1"} open onOpenChange={onOpenChange} />
        </QueryClientProvider>,
    )
    return { ...view, onOpenChange, queryClient }
}

/** Runs the 5s active-build poll the detail query schedules. */
const poll = async () => {
    await act(async () => {
        await vi.advanceTimersByTimeAsync(5000)
    })
}

const lockedNotice = () => screen.queryByText(/Couldn't load the latest workflow data/)
const saveButton = () => screen.getByRole("button", { name: /Save changes|Saving/ })
const activeTab = () => screen.getByRole("tab", { selected: true }).textContent?.replace(/\s+/g, " ").trim()

/** jsdom implements none of these; `installDomStubs` stands in for them. */
const pointerCaptureMembers = [
    "hasPointerCapture",
    "setPointerCapture",
    "releasePointerCapture",
    "scrollIntoView",
] as const

/** Captured before the first stub is installed, so `afterEach` can undo it. */
const originalPointerCaptureDescriptors = pointerCaptureMembers.map((member) =>
    Object.getOwnPropertyDescriptor(Element.prototype, member)
)

beforeEach(() => {
    mocks.workflow = containerWorkflow()
    mocks.updateCalls = []
    mocks.holdUpdates = false
    mocks.releaseUpdate = null
    mocks.fetchApiJson.mockReset().mockImplementation(async () => mocks.workflow)
    mocks.fetchApi.mockReset().mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        if (mocks.holdUpdates) {
            await new Promise<void>((resolve) => {
                mocks.releaseUpdate = resolve
            })
        }
        return { ok: true, status: 200 }
    })
    mocks.push.mockClear()
    mocks.replace.mockClear()
    mocks.toast.error.mockClear()
    mocks.toast.success.mockClear()
    mocks.toast.warning.mockClear()
    installDomStubs()
})

afterEach(() => {
    vi.useRealTimers()
    cleanup()
    vi.unstubAllGlobals()
    restoreDomStubs()
})

it("keeps the editor locked until the opening fetch settles, then loads stored values", async () => {
    let releaseDetail: (() => void) | null = null
    mocks.fetchApiJson.mockImplementation(async () => {
        await new Promise<void>((resolve) => {
            releaseDetail = resolve
        })
        return mocks.workflow
    })

    renderDialog()

    expect(await screen.findByText("Update workflow")).toBeTruthy()
    // Cached values may already be on screen before the refresh settles; the
    // form must not be editable until the opening fetch resolves.
    expect(screen.queryByLabelText("Name")).toBeNull()
    expect(lockedNotice()).toBeNull()

    await act(async () => {
        releaseDetail?.()
    })

    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")
    expect(screen.getByLabelText("Image")).toHaveProperty("value", "alpine:latest")
    expect(screen.getByLabelText("Command argument 1")).toHaveProperty("value", "sh")
    expect(screen.getByLabelText("Command argument 3")).toHaveProperty("value", "echo hi")
    expect(screen.getByLabelText("Environment variable 1")).toHaveProperty("value", "MODE=prod")
    expect(screen.getByLabelText("Timeout (optional)")).toHaveProperty("value", "30s")
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "*/15 * * * *")
    expect(screen.getByLabelText("Timezone").textContent).toContain("UTC")
    expect(screen.getByLabelText("Schedule preset").textContent).toContain("Custom")
    expect(screen.getByLabelText("Max consecutive failures allowed")).toHaveProperty("value", "3")
    expect(activeTab()).toBe("Configuration")
})

it("refuses to edit stale cached values when the opening fetch fails and recovers on retry", async () => {
    mocks.workflow = null
    mocks.fetchApiJson.mockImplementation(async () => {
        if (mocks.workflow === null) throw new Error("failed to fetch workflow details: offline")
        return mocks.workflow
    })

    // The list view already loaded this workflow, so the dialog renders cached
    // values immediately and refreshes behind them.
    renderDialog({ seed: containerWorkflow() })

    expect(await screen.findByText("Update workflow")).toBeTruthy()
    await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalled())
    expect(screen.queryByLabelText("Name")).toBeNull()

    expect(await screen.findByText(/Couldn't load the latest workflow data/)).toBeTruthy()
    expect(screen.queryByLabelText("Name")).toBeNull()
    expect(screen.queryByRole("button", { name: /Save changes/ })).toBeNull()

    await act(async () => {
        mocks.workflow = containerWorkflow({ updated_at: "2026-01-03T00:00:00Z", name: "Recovered container" })
        fireEvent.click(screen.getByRole("button", { name: "Retry" }))
    })

    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Recovered container")
})

it("keeps an already unlocked editor open when a later background refresh fails", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED" })
    mocks.fetchApiJson.mockImplementation(async () => {
        if (mocks.workflow === null) throw new Error("failed to fetch workflow details: offline")
        return mocks.workflow
    })

    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")

    // The opening fetch already succeeded, so later polling failures must not
    // re-lock or blank the editor the user is working in.
    mocks.workflow = null
    await poll()

    expect(screen.getByLabelText("Name")).toHaveProperty("value", "Nightly container")
    expect(lockedNotice()).toBeNull()
})

it("re-initializes a pristine form when a newer workflow version arrives", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED" })
    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")

    mocks.workflow = containerWorkflow({
        build_status: "STARTED",
        name: "Renamed elsewhere",
        cron_expression: "*/45 * * * *",
        timezone: "Europe/London",
        updated_at: "2026-01-05T00:00:00Z",
    })
    await poll()

    await waitFor(() => expect(screen.getByLabelText("Name")).toHaveProperty("value", "Renamed elsewhere"))
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "*/45 * * * *")
    expect(screen.getByLabelText("Timezone").textContent).toContain("Europe/London")
})

it("never overwrites dirty inputs when a newer workflow version arrives", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED" })
    renderDialog()
    const name = await screen.findByLabelText("Name")
    const image = screen.getByLabelText("Image")

    await act(async () => {
        fireEvent.change(name, { target: { value: "My local edit" } })
        fireEvent.change(image, { target: { value: "ubuntu:24.04" } })
    })
    expect(name).toHaveProperty("value", "My local edit")

    mocks.workflow = containerWorkflow({
        build_status: "STARTED",
        name: "Renamed elsewhere",
        cron_expression: "*/45 * * * *",
        timezone: "Europe/London",
        updated_at: "2026-01-06T00:00:00Z",
    })
    await poll()

    // Unsent edits survive the refresh, including fields the user did not
    // touch: saving must not silently drop them.
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My local edit")
    expect(screen.getByLabelText("Image")).toHaveProperty("value", "ubuntu:24.04")
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "*/15 * * * *")
    expect(screen.getByLabelText("Timezone").textContent).toContain("UTC")
    expect(screen.getByLabelText("Schedule preset").textContent).toContain("Custom")
})

it("does not re-initialize dirty inputs when a poll returns the same version", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED" })
    renderDialog()
    const name = await screen.findByLabelText("Name")

    await act(async () => {
        fireEvent.change(name, { target: { value: "My local edit" } })
    })

    // The active-build poll returns a fresh object for the same workflow
    // version when only the build finishes: updated_at is unchanged, so
    // the form is already initialized from this version and the refresh
    // must not reset the dirty edit (or raise a conflict).
    mocks.workflow = containerWorkflow({ build_status: "COMPLETED" })
    await poll()

    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My local edit")
    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()
})

it("keeps a dirty edit submittable when a refresh replaces the retained stored zone", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    // America/New_Zone is stored by a server on newer tzdata than the
    // dashboard catalog: it is retained through validation only as the
    // zone the form was initialized with.
    mocks.workflow = containerWorkflow({ build_status: "STARTED", timezone: "America/New_Zone" })
    const user = userEvent.setup()
    renderDialog()
    const name = await screen.findByLabelText("Name")
    expect(screen.getByLabelText("Timezone").textContent).toContain("America/New_Zone")

    await act(async () => {
        fireEvent.change(name, { target: { value: "My local edit" } })
    })

    // Another session moves the workflow to UTC while the name edit is
    // unsaved. The dirty form keeps the snapshot zone, so the retained
    // allowance must stay bound to that snapshot, not follow the latest
    // fetched zone and start rejecting the picker's own value.
    mocks.workflow = containerWorkflow({
        build_status: "STARTED",
        name: "Renamed elsewhere",
        timezone: "UTC",
        updated_at: "2026-01-06T00:00:00Z",
    })
    await poll()

    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My local edit")
    expect(screen.getByLabelText("Timezone").textContent).toContain("America/New_Zone")
    // The conflict is surfaced, not silently absorbed: saving would
    // overwrite the newer version, so the user chooses explicitly.
    expect(screen.getByText(/changed elsewhere while you were editing/)).toBeTruthy()

    await user.click(screen.getByRole("button", { name: "Keep editing" }))
    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()

    // Dismissal covers only that version: a still newer one re-surfaces
    // the conflict, and the snapshot zone is still the form's zone.
    mocks.workflow = containerWorkflow({
        build_status: "STARTED",
        name: "Renamed again elsewhere",
        timezone: "Europe/London",
        updated_at: "2026-01-07T00:00:00Z",
    })
    await poll()
    expect(screen.getByText(/changed elsewhere while you were editing/)).toBeTruthy()
    expect(screen.getByLabelText("Timezone").textContent).toContain("America/New_Zone")
    await user.click(screen.getByRole("button", { name: "Keep editing" }))

    // The name-only edit is not blocked by the refresh: it saves with
    // the snapshot zone the picker still shows.
    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(body.name).toBe("My local edit")
    expect(body.timezone).toBe("America/New_Zone")
})

it("reloads the latest version from the conflict notice, discarding dirty edits", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED", timezone: "America/New_Zone" })
    const user = userEvent.setup()
    renderDialog()
    const name = await screen.findByLabelText("Name")

    await act(async () => {
        fireEvent.change(name, { target: { value: "My local edit" } })
    })
    mocks.workflow = containerWorkflow({
        build_status: "STARTED",
        name: "Renamed elsewhere",
        cron_expression: "*/45 * * * *",
        timezone: "UTC",
        updated_at: "2026-01-06T00:00:00Z",
    })
    await poll()
    expect(screen.getByText(/changed elsewhere while you were editing/)).toBeTruthy()

    await user.click(screen.getByRole("button", { name: "Reload latest" }))

    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "Renamed elsewhere")
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "*/45 * * * *")
    expect(screen.getByLabelText("Timezone").textContent).toContain("UTC")

    // The reloaded snapshot is the new retained-zone basis: saving now
    // submits the latest values, not the discarded snapshot zone.
    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(body.name).toBe("Renamed elsewhere")
    expect(body.timezone).toBe("UTC")
})

it("moves the retained-zone snapshot with a pristine refresh away from a newer stored zone", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED", timezone: "America/New_Zone" })
    const user = userEvent.setup()
    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")
    expect(screen.getByLabelText("Timezone").textContent).toContain("America/New_Zone")

    mocks.workflow = containerWorkflow({
        build_status: "STARTED",
        name: "Renamed elsewhere",
        timezone: "UTC",
        updated_at: "2026-01-06T00:00:00Z",
    })
    await poll()

    // Pristine forms follow the refresh with no conflict notice.
    await waitFor(() => expect(screen.getByLabelText("Name")).toHaveProperty("value", "Renamed elsewhere"))
    expect(screen.getByLabelText("Timezone").textContent).toContain("UTC")
    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()

    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    expect(JSON.parse(String(mocks.updateCalls[0].init?.body)).timezone).toBe("UTC")
})

it("submits the edited payload with an idempotency key and closes on success", async () => {
    mocks.workflow = heartbeatWorkflow()
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")

    await act(async () => {
        fireEvent.change(screen.getByLabelText("Name"), { target: { value: "API heartbeat v2" } })
    })
    await user.click(screen.getByLabelText("Endpoint URL"))
    await user.keyboard("?probe=1")
    await user.click(saveButton())

    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const [call] = mocks.updateCalls
    expect(call.url).toBe("/workflows/w1")
    expect(call.init?.method).toBe("PUT")
    expect((call.init?.headers as Record<string, string>)["Idempotency-Key"]).toBe("idempotency-key")
    expect(JSON.parse(String(call.init?.body))).toEqual({
        name: "API heartbeat v2",
        payload: JSON.stringify({
            endpoint: "https://example.com/health?probe=1",
            expected_status_code: 204,
            headers: { "X-Token": "secret" },
            timeout: "10s",
        }),
        cron_expression: "*/5 * * * *",
        timezone: "America/New_York",
        max_consecutive_job_failures_allowed: 4,
    })
    expect(onOpenChange).toHaveBeenCalledWith(false)
    expect(mocks.toast.success).toHaveBeenCalledWith("Workflow updated")
})

it("fills a heartbeat workflow whose stored payload carries no fields from blank defaults", async () => {
    mocks.workflow = heartbeatWorkflow({ payload: "{}" })
    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")

    expect(screen.getByLabelText("Endpoint URL")).toHaveProperty("value", "")
    expect(screen.getByLabelText("Expected Status Code")).toHaveProperty("value", "200")
    expect(screen.getByLabelText("Timeout (optional)")).toHaveProperty("value", "")
    expect(screen.queryByLabelText("Header 1 name")).toBeNull()
})

it("fills a container workflow whose stored payload is missing from blank defaults", async () => {
    mocks.workflow = containerWorkflow({ payload: undefined })
    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")

    expect(screen.getByLabelText("Image")).toHaveProperty("value", "")
    expect(screen.queryByLabelText("Command argument 1")).toBeNull()
    expect(screen.queryByLabelText("Environment variable 1")).toBeNull()
    expect(screen.getByLabelText("Timeout (optional)")).toHaveProperty("value", "")
})

it("blocks editing and closing while the save is in flight", async () => {
    mocks.holdUpdates = true
    mocks.workflow = heartbeatWorkflow()
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")

    await user.click(saveButton())

    expect(await screen.findByRole("button", { name: /Saving/ })).toHaveProperty("disabled", true)
    expect(screen.getByRole("button", { name: "Cancel" })).toHaveProperty("disabled", true)
    expect(screen.getByRole("tab", { name: /Schedule/ })).toHaveProperty("disabled", true)

    // Neither the cancel button nor the escape key may abandon a save.
    await user.keyboard("{Escape}")
    expect(onOpenChange).not.toHaveBeenCalled()

    await act(async () => {
        mocks.releaseUpdate?.()
    })

    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
})

it("closes on escape once the editor is idle", async () => {
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")

    await user.keyboard("{Escape}")

    expect(onOpenChange).toHaveBeenCalledWith(false)
    expect(mocks.updateCalls).toHaveLength(0)
})

it("keeps the dialog open and reports a rejected save", async () => {
    mocks.workflow = heartbeatWorkflow()
    mocks.fetchApi.mockImplementation(async () => {
        throw new Error("failed to update workflow: 409 conflict")
    })
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")

    await user.click(saveButton())

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("failed to update workflow: 409 conflict"))
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(screen.getByRole("button", { name: /Save changes/ })).toHaveProperty("disabled", false)
})

it("submits a schedule browser data shows never occurring and reports the server rejection", async () => {
    // 02:30 on October 1 when it is a Sunday always falls in the
    // Australia/Sydney spring-forward gap. Browser timezone data can lag
    // the server's, so the form warns advisedly but must let the save
    // through for the server to decide; when the server rejects it as
    // never occurring, its message reaches the user and the dialog stays
    // open with the edit intact.
    mocks.workflow = heartbeatWorkflow({ timezone: "Australia/Sydney" })
    const rejection = "failed to update workflow: invalid schedule: cron expression \"30 2 */100 10 */7\" has no occurrence in timezone Australia/Sydney; check the scheduled time as well as the day-of-month and month fields"
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        throw new Error(rejection)
    })
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")

    await act(async () => {
        fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "30 2 */100 10 */7" } })
    })
    expect(await screen.findByText(/may never run there\. You can still save/)).toBeTruthy()

    await user.click(saveButton())

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith(rejection))
    expect(mocks.updateCalls).toHaveLength(1)
    expect(JSON.parse(String(mocks.updateCalls[0].init?.body))).toMatchObject({
        cron_expression: "30 2 */100 10 */7",
        timezone: "Australia/Sydney",
    })
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "30 2 */100 10 */7")
    expect(screen.getByRole("button", { name: /Save changes/ })).toHaveProperty("disabled", false)
})

it("keeps the dialog open and reports invalid edits on the section that failed", async () => {
    mocks.workflow = containerWorkflow()
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")

    // An invalid configuration field keeps the dialog open and explains why.
    await act(async () => {
        fireEvent.change(screen.getByLabelText("Image"), { target: { value: "" } })
    })
    await user.click(saveButton())

    expect(await screen.findByText("Container image is required")).toBeTruthy()
    expect(mocks.updateCalls).toHaveLength(0)
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(activeTab()).toBe("Configuration")

    // A schedule-only failure moves the view to the schedule section.
    await act(async () => {
        fireEvent.change(screen.getByLabelText("Image"), { target: { value: "alpine:latest" } })
    })
    await user.click(screen.getByRole("tab", { name: /Schedule/ }))
    await act(async () => {
        fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "60 * * * *" } })
    })
    await user.click(saveButton())

    expect(await screen.findByText(/Invalid minute field/)).toBeTruthy()
    expect(mocks.updateCalls).toHaveLength(0)
    expect(activeTab()).toBe("Schedule")
})

it("closes without saving when the editor is cancelled", async () => {
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")

    await user.click(screen.getByRole("button", { name: "Cancel" }))

    expect(onOpenChange).toHaveBeenCalledWith(false)
    expect(mocks.updateCalls).toHaveLength(0)
})

it("renders nothing and fetches nothing while the dialog is closed", () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
        <QueryClientProvider client={queryClient}>
            <UpdateWorkflowDialog workflowId="w1" open={false} onOpenChange={vi.fn()} />
        </QueryClientProvider>,
    )
    expect(screen.queryByText("Update workflow")).toBeNull()
    expect(mocks.fetchApiJson).not.toHaveBeenCalled()
})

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
    }
    if (!Element.prototype.scrollIntoView) {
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

/** Puts the shared prototype back the way this file found it. */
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

it("blocks an empty cron expression and allows a corrected one", async () => {
    mocks.workflow = heartbeatWorkflow()
    const user = userEvent.setup()
    renderDialog()
    await screen.findByLabelText("Name")
    await user.clear(screen.getByLabelText("Cron expression"))
    await user.click(saveButton())
    expect(await screen.findByText("Cron expression is required")).toBeTruthy()
    expect(mocks.updateCalls).toHaveLength(0)
    await user.type(screen.getByLabelText("Cron expression"), "*/10 * * * *")
    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(body.cron_expression).toBe("*/10 * * * *")
    // The stored timezone is preserved when only the expression changes.
    expect(body.timezone).toBe("America/New_York")
})

it("shows the preset matching the stored schedule and saves a changed preset", async () => {
    mocks.workflow = containerWorkflow({ cron_expression: "0 0 * * *", timezone: "Europe/London" })
    const user = userEvent.setup()
    renderDialog()
    await screen.findByLabelText("Name")
    await user.click(screen.getByRole("tab", { name: /Schedule/ }))

    expect(screen.getByLabelText("Schedule preset").textContent).toContain("Daily")
    expect(screen.getByText(/Runs daily at 00:00 \(Europe\/London\)/)).toBeTruthy()

    await user.click(screen.getByLabelText("Schedule preset"))
    await user.click(await screen.findByRole("option", { name: "Hourly" }))
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "0 * * * *")

    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(body.cron_expression).toBe("0 * * * *")
    expect(body.timezone).toBe("Europe/London")
})

it.each([
    ["terminated", { terminated_at: "2026-01-03T00:00:00Z" }],
    ["not yet completed", { build_status: "STARTED" }],
] as const)("previews only the configured schedule for a %s workflow", async (_label, overrides) => {
    mocks.workflow = containerWorkflow({ cron_expression: "0 0 * * *", timezone: "Europe/London", ...overrides })
    const user = userEvent.setup()
    renderDialog()
    await screen.findByLabelText("Name")
    await user.click(screen.getByRole("tab", { name: /Schedule/ }))

    // Consistent with the card and details: no claim that it runs and no
    // next occurrence for a workflow that cannot run.
    expect(screen.getByText("Configured schedule: daily at 00:00 (Europe/London).")).toBeTruthy()
    expect(screen.queryByText(/Runs daily/)).toBeNull()
    expect(screen.queryByText(/Next cron occurrence:/)).toBeNull()
    expect(screen.getByText(/Choose the configured schedule/)).toBeTruthy()
})

it("loads and re-saves __proto__ header and env names without dropping them", async () => {
    // Stored payloads carrying "__proto__" as an own JSON property must
    // survive parsing into the form and serializing back out.
    mocks.workflow = heartbeatWorkflow({
        payload: JSON.stringify({
            endpoint: "https://example.com/health",
            expected_status_code: 200,
            headers: Object.fromEntries([["__proto__", "header-value"]]),
        }),
    })
    const user = userEvent.setup()
    renderDialog()
    await screen.findByLabelText("Name")
    expect(screen.getByLabelText("Header 1 name")).toHaveProperty("value", "__proto__")
    expect(screen.getByLabelText("Header 1 value")).toHaveProperty("value", "header-value")
    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const heartbeatBody = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(Object.entries(JSON.parse(heartbeatBody.payload).headers)).toEqual([["__proto__", "header-value"]])
    cleanup()

    mocks.workflow = containerWorkflow({
        payload: JSON.stringify({
            image: "alpine:latest",
            env: Object.fromEntries([["__proto__", "env-value"]]),
        }),
    })
    mocks.updateCalls = []
    renderDialog()
    await screen.findByLabelText("Name")
    expect(screen.getByLabelText("Environment variable 1")).toHaveProperty("value", "__proto__=env-value")
    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const containerBody = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(Object.entries(JSON.parse(containerBody.payload).env)).toEqual([["__proto__", "env-value"]])
})
