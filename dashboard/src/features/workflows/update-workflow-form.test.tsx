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
import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import type { Workflow } from "./types"
import { UpdateWorkflowDialog } from "./update-workflow-dialog"

// The schedule preview hook is the WebAssembly worker boundary; the
// hook, client and worker have their own tests, so dialog tests
// answer previews synchronously as a successful next occurrence.
vi.mock("./use-schedule-preview", () => ({
    useSchedulePreview: (expression: string | null, timezone: string, after: Date) =>
        !expression
            ? { status: "idle" }
            : expression.includes("*/100")
                ? { status: "error", errorKind: "no_occurrence", message: "never" }
                : { status: "success", next: new Date(after.getTime() + 86_400_000), timezone, nextOffsetSeconds: 0 },
}))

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
    keyCounter: 0,
    updateRevision: 2,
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
    createIdempotencyKey: () => `idempotency-key-${++mocks.keyCounter}`,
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
    schedule: { cron_expression: "*/15 * * * *", timezone: "UTC" },
    max_consecutive_job_failures_allowed: 3,
    log_retention: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    config_revision: 1,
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
    schedule: { cron_expression: "*/5 * * * *", timezone: "America/New_York" },
    max_consecutive_job_failures_allowed: 4,
    log_retention: false,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    config_revision: 1,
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
    mocks.keyCounter = 0
    mocks.updateRevision = 2
    mocks.fetchApiJson.mockReset().mockImplementation(async () => mocks.workflow)
    mocks.fetchApi.mockReset().mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        if (mocks.holdUpdates) {
            await new Promise<void>((resolve) => {
                mocks.releaseUpdate = resolve
            })
        }
        return { ok: true, status: 200, json: async () => ({ config_revision: mocks.updateRevision }) }
    })
    mocks.push.mockClear()
    mocks.replace.mockClear()
    mocks.toast.error.mockClear()
    mocks.toast.success.mockClear()
    mocks.toast.warning.mockClear()
    installDomStubs()
})

afterEach(() => {
    onlineManager.setOnline(true)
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
    expect(screen.getByLabelText("Schedule preset").textContent).toContain("Every 15 minutes")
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
        schedule: { cron_expression: "*/45 * * * *", timezone: "Europe/London" },
        updated_at: "2026-01-05T00:00:00Z",
        config_revision: 2,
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
        schedule: { cron_expression: "*/45 * * * *", timezone: "Europe/London" },
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    await poll()

    // Unsent edits survive the refresh, including fields the user did not
    // touch: saving must not silently drop them.
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My local edit")
    expect(screen.getByLabelText("Image")).toHaveProperty("value", "ubuntu:24.04")
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "*/15 * * * *")
    expect(screen.getByLabelText("Timezone").textContent).toContain("UTC")
    expect(screen.getByLabelText("Schedule preset").textContent).toContain("Every 15 minutes")
})

it("does not warn or re-initialize dirty inputs when only the build finishes", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED" })
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    const name = await screen.findByLabelText("Name")

    await act(async () => {
        fireEvent.change(name, { target: { value: "My local edit" } })
    })

    // Build completion moves updated_at but not config_revision: the
    // editable configuration is the one the form loaded, so the
    // refresh must not reset the dirty edit or raise a false conflict.
    mocks.workflow = containerWorkflow({
        build_status: "COMPLETED",
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 1,
    })
    await poll()

    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My local edit")
    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()

    // And the save is accepted against the snapshot revision.
    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(body.name).toBe("My local edit")
    expect(body.expected_config_revision).toBe(1)
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
})

it("keeps a dirty edit submittable when a refresh replaces the retained stored zone", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    // America/New_Zone is stored by a server on newer tzdata than the
    // dashboard catalog: it is retained through validation only as the
    // zone the form was initialized with.
    mocks.workflow = containerWorkflow({ build_status: "STARTED", schedule: { cron_expression: "*/15 * * * *", timezone: "America/New_Zone" } })
    const user = userEvent.setup()
    renderDialog()
    const name = await screen.findByLabelText("Name")
    expect(screen.getByLabelText("Timezone").textContent).toContain("America/New_Zone")
    expect(screen.getByText(/not in the supported timezone list/)).toBeTruthy()
    expect(screen.getByText(/server may reject/)).toBeTruthy()
    expect(screen.queryByText(/You can still save/)).toBeNull()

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
        schedule: { cron_expression: "*/15 * * * *", timezone: "UTC" },
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    await poll()

    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My local edit")
    expect(screen.getByLabelText("Timezone").textContent).toContain("America/New_Zone")
    // The conflict is surfaced, not silently absorbed: saving cannot
    // overwrite the newer version without an explicit choice.
    expect(screen.getByText(/changed elsewhere while you were editing/)).toBeTruthy()

    await user.click(screen.getByRole("button", { name: "Keep editing" }))
    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()

    // Dismissal covers only that version: a still newer one re-surfaces
    // the conflict, and the snapshot zone is still the form's zone.
    mocks.workflow = containerWorkflow({
        build_status: "STARTED",
        name: "Renamed again elsewhere",
        schedule: { cron_expression: "*/15 * * * *", timezone: "Europe/London" },
        updated_at: "2026-01-07T00:00:00Z",
        config_revision: 3,
    })
    await poll()
    expect(screen.getByText(/changed elsewhere while you were editing/)).toBeTruthy()
    expect(screen.getByLabelText("Timezone").textContent).toContain("America/New_Zone")
    await user.click(screen.getByRole("button", { name: "Keep editing" }))

    // The name-only edit is not blocked by validation: it submits with
    // the snapshot zone the picker still shows and the snapshot
    // revision. The server refuses it as stale, and only the explicit
    // overwrite resubmits — against the fresh revision, still with
    // the retained snapshot zone.
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        const submitted = JSON.parse(String(init?.body))
        if (submitted.expected_config_revision !== 3) {
            throw Object.assign(new Error("failed to update workflow: configuration changed"), { status: 409 })
        }
        return { ok: true, status: 200, json: async () => ({ config_revision: 4 }) }
    })
    await user.click(saveButton())
    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()
    expect(screen.getByText("Latest: Europe/London")).toBeTruthy()
    expect(screen.getByText("Your edits: America/New_Zone")).toBeTruthy()
    expect(mocks.updateCalls).toHaveLength(1)
    expect(JSON.parse(String(mocks.updateCalls[0].init?.body))).toMatchObject({
        name: "My local edit",
        schedule: { timezone: "America/New_Zone" },
        expected_config_revision: 1,
    })

    await user.click(screen.getByRole("button", { name: "Overwrite latest" }))
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(2))
    expect(JSON.parse(String(mocks.updateCalls[1].init?.body))).toMatchObject({
        name: "My local edit",
        schedule: { timezone: "America/New_Zone" },
        expected_config_revision: 3,
    })
    // The overwrite is a new intent under a fresh idempotency key.
    const keys = mocks.updateCalls.map((call) => (call.init?.headers as Record<string, string>)["Idempotency-Key"])
    expect(keys[0]).not.toBe(keys[1])
})

it("reloads the latest version from the conflict notice, discarding dirty edits", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED", schedule: { cron_expression: "*/15 * * * *", timezone: "America/New_Zone" } })
    const user = userEvent.setup()
    renderDialog()
    const name = await screen.findByLabelText("Name")

    await act(async () => {
        fireEvent.change(name, { target: { value: "My local edit" } })
    })
    mocks.workflow = containerWorkflow({
        build_status: "STARTED",
        name: "Renamed elsewhere",
        schedule: { cron_expression: "*/45 * * * *", timezone: "UTC" },
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    await poll()
    expect(screen.getByText(/changed elsewhere while you were editing/)).toBeTruthy()

    await user.click(screen.getByRole("button", { name: "Reload latest" }))

    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "Renamed elsewhere")
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "*/45 * * * *")
    expect(screen.getByLabelText("Timezone").textContent).toContain("UTC")

    // The reloaded snapshot is the new basis: saving now submits the
    // latest values and revision, not the discarded snapshot's.
    mocks.updateRevision = 3
    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(body.name).toBe("Renamed elsewhere")
    expect(body.schedule.timezone).toBe("UTC")
    expect(body.expected_config_revision).toBe(2)
})

it("moves the retained-zone snapshot with a pristine refresh away from a newer stored zone", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED", schedule: { cron_expression: "*/15 * * * *", timezone: "America/New_Zone" } })
    const user = userEvent.setup()
    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")
    expect(screen.getByLabelText("Timezone").textContent).toContain("America/New_Zone")

    mocks.workflow = containerWorkflow({
        build_status: "STARTED",
        name: "Renamed elsewhere",
        schedule: { cron_expression: "*/15 * * * *", timezone: "UTC" },
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    await poll()

    // Pristine forms follow the refresh with no conflict notice.
    await waitFor(() => expect(screen.getByLabelText("Name")).toHaveProperty("value", "Renamed elsewhere"))
    expect(screen.getByLabelText("Timezone").textContent).toContain("UTC")
    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()

    mocks.updateRevision = 3
    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(body.schedule.timezone).toBe("UTC")
    // The pristine snapshot followed the refresh, revision included.
    expect(body.expected_config_revision).toBe(2)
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
    expect((call.init?.headers as Record<string, string>)["Idempotency-Key"]).toBe("idempotency-key-1")
    expect(JSON.parse(String(call.init?.body))).toEqual({
        name: "API heartbeat v2",
        payload: JSON.stringify({
            endpoint: "https://example.com/health?probe=1",
            expected_status_code: 204,
            headers: { "X-Token": "secret" },
            timeout: "10s",
        }),
        schedule: { cron_expression: "*/5 * * * *", timezone: "America/New_York" },
        max_consecutive_job_failures_allowed: 4,
        expected_config_revision: 1,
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
        throw Object.assign(new Error("failed to update workflow: 500 internal"), { status: 500 })
    })
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")

    await user.click(saveButton())

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("failed to update workflow: 500 internal"))
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(screen.getByRole("button", { name: /Save changes/ })).toHaveProperty("disabled", false)
})

it("submits a schedule the preview shows never occurring and reports the server rejection", async () => {
    // 02:30 on October 1 when it is a Sunday always falls in the
    // Australia/Sydney spring-forward gap. The preview's embedded
    // timezone data can differ from the server's, so the form warns
    // advisedly but must let the save
    // through for the server to decide; when the server rejects it as
    // never occurring, its message reaches the user and the dialog stays
    // open with the edit intact.
    mocks.workflow = heartbeatWorkflow({ schedule: { cron_expression: "*/5 * * * *", timezone: "Australia/Sydney" } })
    const rejection = "failed to update workflow: invalid schedule: cron expression \"30 2 */100 10 */7\" has no occurrence in timezone Australia/Sydney; check the scheduled time as well as the day-of-month and month fields"
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        throw new Error(rejection)
    })
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")
    // The preview loads only once the schedule tab is active.
    await user.click(screen.getByRole("tab", { name: /Schedule/ }))

    await act(async () => {
        fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "30 2 */100 10 */7" } })
    })
    expect(await screen.findByText(/may never run there\. You can still save/)).toBeTruthy()

    await user.click(saveButton())

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith(rejection))
    expect(mocks.updateCalls).toHaveLength(1)
    expect(JSON.parse(String(mocks.updateCalls[0].init?.body))).toMatchObject({
        schedule: { cron_expression: "30 2 */100 10 */7", timezone: "Australia/Sydney" },
        expected_config_revision: 1,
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
    expect(body.schedule.cron_expression).toBe("*/10 * * * *")
    // The stored timezone is preserved when only the expression changes.
    expect(body.schedule.timezone).toBe("America/New_York")
})

it("shows the preset matching the stored schedule and saves a changed preset", async () => {
    mocks.workflow = containerWorkflow({ schedule: { cron_expression: "0 0 * * *", timezone: "Europe/London" } })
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
    expect(body.schedule.cron_expression).toBe("0 * * * *")
    expect(body.schedule.timezone).toBe("Europe/London")
})

it.each([
    ["terminated", { terminated_at: "2026-01-03T00:00:00Z" }],
    ["not yet completed", { build_status: "STARTED" }],
] as const)("previews only the configured schedule for a %s workflow", async (_label, overrides) => {
    mocks.workflow = containerWorkflow({ schedule: { cron_expression: "0 0 * * *", timezone: "Europe/London" }, ...overrides })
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
    // Saving a terminated workflow reactivates it; that is warned up
    // front, while a merely unfinished build carries no such warning.
    if (_label === "terminated") {
        expect(screen.getByText(/This workflow is terminated\. Saving your changes will reactivate it\./)).toBeTruthy()
    } else {
        expect(screen.queryByText(/will reactivate it/)).toBeNull()
    }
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

/**
 * Simulates the server's optimistic-concurrency refusal: a save whose
 * expected revision is not the latest revision is refused with 409 and
 * applies nothing (the latest version only becomes visible to the
 * dialog's follow-up fetch); a save against the latest revision is
 * accepted and produces `acceptedRevision`.
 */
function refuseStaleSaves(latest: Workflow, acceptedRevision: number) {
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        const submitted = JSON.parse(String(init?.body))
        if (submitted.expected_config_revision !== latest.config_revision) {
            mocks.workflow = latest
            throw Object.assign(new Error("failed to update workflow: configuration changed"), { status: 409 })
        }
        mocks.workflow = {
            ...latest,
            name: submitted.name,
            payload: submitted.payload,
            schedule: submitted.schedule,
            max_consecutive_job_failures_allowed: submitted.max_consecutive_job_failures_allowed,
            updated_at: "2026-01-08T00:00:00Z",
            config_revision: acceptedRevision,
        }
        return { ok: true, status: 200, json: async () => ({ config_revision: acceptedRevision }) }
    })
}

it("refuses a stale name-only save instead of restoring the old schedule, until explicitly overwritten", async () => {
    // Two editors load revision 1. The other editor saves a new name,
    // schedule, timezone, threshold and image (revision 2) while this
    // editor only renames. The stale save must not silently restore
    // the old cron over the newer configuration.
    const latest = containerWorkflow({
        name: "Renamed elsewhere",
        payload: JSON.stringify({ image: "ubuntu:24.04", cmd: ["sh", "-c", "echo hi"], env: { MODE: "prod" }, timeout: "30s" }),
        schedule: { cron_expression: "*/45 * * * *", timezone: "Europe/London" },
        max_consecutive_job_failures_allowed: 5,
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    refuseStaleSaves(latest, 3)
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    const name = await screen.findByLabelText("Name")
    await act(async () => {
        fireEvent.change(name, { target: { value: "My rename" } })
    })

    await user.click(saveButton())

    // Refused, nothing applied, and the review shows latest vs edits.
    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()
    expect(mocks.updateCalls).toHaveLength(1)
    expect(JSON.parse(String(mocks.updateCalls[0].init?.body))).toMatchObject({
        name: "My rename",
        schedule: { cron_expression: "*/15 * * * *" },
        expected_config_revision: 1,
    })
    expect(screen.getByText("Latest: Renamed elsewhere")).toBeTruthy()
    expect(screen.getByText("Your edits: My rename")).toBeTruthy()
    expect(screen.getByText("Latest: */45 * * * *")).toBeTruthy()
    expect(screen.getByText("Your edits: */15 * * * *")).toBeTruthy()
    expect(screen.getByText("Latest: Europe/London")).toBeTruthy()
    expect(screen.getByText("Your edits: UTC")).toBeTruthy()
    expect(screen.getByText("Latest: 5")).toBeTruthy()
    expect(screen.getByText("Your edits: 3")).toBeTruthy()
    expect(screen.getByText("Latest: Changed elsewhere")).toBeTruthy()
    expect(mocks.toast.error).not.toHaveBeenCalled()
    expect(onOpenChange).not.toHaveBeenCalled()
    // The form is frozen while the choice is reviewed.
    expect(screen.getByLabelText("Name").matches(":disabled")).toBe(true)

    // Only the explicit overwrite resubmits, against the fresh
    // revision and under a fresh idempotency key.
    await user.click(screen.getByRole("button", { name: "Overwrite latest" }))
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(2))
    expect(JSON.parse(String(mocks.updateCalls[1].init?.body))).toMatchObject({
        name: "My rename",
        schedule: { cron_expression: "*/15 * * * *" },
        expected_config_revision: 2,
    })
    const keys = mocks.updateCalls.map((call) => (call.init?.headers as Record<string, string>)["Idempotency-Key"])
    expect(keys[0]).not.toBe(keys[1])
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(mocks.toast.success).toHaveBeenCalledWith("Workflow updated")
})

it("keeps the conflict comparison readable and its actions reachable when it is tall", async () => {
    // The dialog clips at 90dvh and the form stays frozen until the
    // review is resolved. On a short landscape viewport the fixed
    // sections (header, tab bar, footer, notice chrome) alone exceed
    // the dialog height, so merely shrinking the notice collapses
    // the comparison to zero height while Overwrite stays clickable.
    // The review therefore takes the dialog body over: the frozen
    // form and the redundant footer leave the layout, the notice
    // flexes into the remaining height, and the comparison scrolls
    // inside it above pinned actions. jsdom has no layout, so this
    // pins the structural contract that geometry relies on.
    const latest = containerWorkflow({
        name: "renamed-elsewhere-with-a-very-long-unbroken-workflow-name-that-cannot-wrap-naturally",
        schedule: { cron_expression: "0,15,30,45 0,6,12,18 1,8,15,22,29 1,3,5,7,9,11 0,1,2,3,4,5,6", timezone: "America/Argentina/Buenos_Aires" },
        max_consecutive_job_failures_allowed: 5,
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    refuseStaleSaves(latest, 3)
    const user = userEvent.setup()
    renderDialog()
    const name = await screen.findByLabelText("Name")
    await act(async () => {
        fireEvent.change(name, { target: { value: "my-own-long-unbroken-workflow-name-edit-here" } })
    })
    await user.click(saveButton())
    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()

    const notice = screen.getByText(/Your save was not applied/).closest('[role="alert"]')
    expect(notice).toBeTruthy()
    // The notice flexes into the height the header leaves instead of
    // competing with the frozen form and footer for it: both are out
    // of the layout while the review is up, so their fixed heights
    // cannot squeeze the comparison to zero.
    expect(notice?.className).toContain("min-h-0")
    expect(notice?.className).toContain("flex-1")
    expect(notice?.className).not.toContain("shrink-0")
    expect(screen.getByLabelText("Name").closest('[data-slot="tabs"]')?.className).toContain("hidden")
    expect(screen.queryByRole("button", { name: "Save changes" })).toBeNull()
    expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull()
    const scrollRegion = notice?.querySelector(".overflow-y-auto")
    expect(scrollRegion).toBeTruthy()
    expect(scrollRegion?.className).toContain("min-h-0")
    expect(scrollRegion?.className).toContain("flex-1")
    // Keyboard users can scroll the comparison before choosing, and
    // the compact header leaves it more of a short dialog.
    expect(scrollRegion?.getAttribute("tabindex")).toBe("0")
    expect(scrollRegion?.getAttribute("aria-label")).toBe("Latest version compared with your edits")
    expect(screen.getByText("Edit your configuration or schedule, then save your changes.").className).toContain("hidden")
    expect(scrollRegion?.textContent).toContain("Latest: renamed-elsewhere")
    // Long names and cron expressions wrap instead of overflowing.
    const values = scrollRegion?.querySelectorAll("dd") ?? []
    expect(values.length).toBeGreaterThan(0)
    for (const value of values) {
        expect(value.className).toContain("wrap-anywhere")
    }
    // The resolution actions sit outside the scrollable region in a
    // non-shrinking two-row grid (Overwrite spanning, Reload/Keep
    // sharing), so narrow viewports cannot stack three fixed rows
    // and squeeze the comparison back to zero height.
    for (const label of ["Overwrite latest", "Reload latest", "Keep editing"]) {
        const button = screen.getByRole("button", { name: label })
        expect(scrollRegion?.contains(button)).toBe(false)
        expect(button.parentElement?.className).toContain("shrink-0")
        expect(button.parentElement?.className).toContain("grid-cols-2")
    }
    expect(screen.getByRole("button", { name: "Overwrite latest" }).className).toContain("col-span-2")

    // Keeping editing restores the form and footer: the takeover
    // hid them, it did not unmount the edits.
    await user.click(screen.getByRole("button", { name: "Keep editing" }))
    expect(screen.queryByText(/Your save was not applied/)).toBeNull()
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "my-own-long-unbroken-workflow-name-edit-here")
    expect(screen.getByLabelText("Name").closest('[data-slot="tabs"]')?.className).not.toContain("hidden")
    expect(screen.getByRole("button", { name: "Save changes" })).toBeTruthy()
    expect(screen.getByRole("button", { name: "Cancel" })).toBeTruthy()
})

it("keeps editing after a refused save without rebasing, then reloads the latest from the review", async () => {
    const latest = containerWorkflow({
        name: "Renamed elsewhere",
        schedule: { cron_expression: "*/45 * * * *", timezone: "Europe/London" },
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    refuseStaleSaves(latest, 3)
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    const name = await screen.findByLabelText("Name")
    await act(async () => {
        fireEvent.change(name, { target: { value: "My rename" } })
    })
    await user.click(saveButton())
    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()

    // Keeping editing unfreezes the form but does not rebase it: the
    // next save still expects the snapshot revision and is refused
    // again, now reviewing the further edit.
    await user.click(screen.getByRole("button", { name: "Keep editing" }))
    expect(screen.queryByText(/Your save was not applied/)).toBeNull()
    // The reviewed revision does not re-raise the refresh notice.
    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()
    expect(screen.getByLabelText("Name").matches(":disabled")).toBe(false)
    await act(async () => {
        fireEvent.change(screen.getByLabelText("Name"), { target: { value: "My rename v2" } })
    })
    await user.click(saveButton())
    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()
    expect(screen.getByText("Your edits: My rename v2")).toBeTruthy()
    expect(mocks.updateCalls).toHaveLength(2)
    expect(mocks.updateCalls.map((call) => JSON.parse(String(call.init?.body)).expected_config_revision)).toEqual([1, 1])

    // Reloading from the review discards the edits for the latest
    // version; saving then expects the latest revision.
    await user.click(screen.getByRole("button", { name: "Reload latest" }))
    expect(screen.queryByText(/Your save was not applied/)).toBeNull()
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "Renamed elsewhere")
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "*/45 * * * *")
    expect(screen.getByLabelText("Timezone").textContent).toContain("Europe/London")

    await user.click(saveButton())
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(3))
    expect(JSON.parse(String(mocks.updateCalls[2].init?.body))).toMatchObject({
        name: "Renamed elsewhere",
        schedule: { cron_expression: "*/45 * * * *", timezone: "Europe/London" },
        expected_config_revision: 2,
    })
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
})

it("keeps the edits and explains when the latest version cannot be loaded after a refused save", async () => {
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    const name = await screen.findByLabelText("Name")
    await act(async () => {
        fireEvent.change(name, { target: { value: "My rename" } })
    })
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        throw Object.assign(new Error("failed to update workflow: configuration changed"), { status: 409 })
    })
    let rejectLatest: ((_error: Error) => void) | null = null
    mocks.fetchApiJson.mockImplementation(async () => {
        await new Promise<never>((_resolve, reject) => {
            rejectLatest = reject
        })
    })

    await user.click(saveButton())

    // While the latest version loads, the form stays frozen.
    expect(await screen.findByRole("button", { name: /Loading latest/ })).toHaveProperty("disabled", true)
    await act(async () => {
        rejectLatest?.(new Error("failed to fetch workflow details: offline"))
    })

    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith(
        "This workflow changed elsewhere, but the latest version couldn't be loaded. Your edits are kept; try saving again.",
    ))
    expect(screen.queryByText(/Your save was not applied/)).toBeNull()
    expect(screen.queryByRole("button", { name: "Overwrite latest" })).toBeNull()
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My rename")
    expect(screen.getByRole("button", { name: /Save changes/ })).toHaveProperty("disabled", false)
    expect(onOpenChange).not.toHaveBeenCalled()
})

it("keeps Cancel usable and retries when the post-409 refresh pauses offline", async () => {
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    const name = await screen.findByLabelText("Name")
    await act(async () => {
        fireEvent.change(name, { target: { value: "My rename" } })
    })
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        // Connectivity drops after the 409, so the latest-version
        // refetch pauses instead of rejecting.
        onlineManager.setOnline(false)
        throw Object.assign(new Error("failed to update workflow: configuration changed"), { status: 409 })
    })
    mocks.fetchApiJson.mockImplementation(async () => containerWorkflow({
        name: "Renamed elsewhere",
        updated_at: "2026-01-05T00:00:00Z",
        config_revision: 2,
    }))

    await user.click(saveButton())

    // Paused, not failed: edits kept, Cancel usable, retry offered.
    expect(await screen.findByText(/loading the latest version is paused/)).toBeTruthy()
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My rename")
    const cancel = screen.getByRole("button", { name: "Cancel" })
    expect(cancel).toHaveProperty("disabled", false)
    await user.click(cancel)
    expect(onOpenChange).toHaveBeenCalledWith(false)

    // Retry while still offline stays paused without losing edits.
    await user.click(screen.getByRole("button", { name: "Retry" }))
    expect(screen.getByText(/loading the latest version is paused/)).toBeTruthy()
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My rename")

    await act(async () => {
        onlineManager.setOnline(true)
    })
    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()
    expect(screen.getByText("Your edits: My rename")).toBeTruthy()

    // Overwriting while connectivity drops again pauses the re-review
    // with the conflict review already up: the paused notice renders
    // inside the comparison scroll region instead of stacking a
    // fixed-height banner that would squeeze the comparison, and the
    // actions show the loading state the hidden footer used to carry.
    await user.click(screen.getByRole("button", { name: "Overwrite latest" }))
    const paused = await screen.findByText(/loading the latest version is paused/)
    expect(paused.closest(".overflow-y-auto")).toBeTruthy()
    expect(screen.getAllByText(/loading the latest version is paused/)).toHaveLength(1)
    expect(screen.getByText("Your edits: My rename")).toBeTruthy()
    const overwrite = screen.getByRole("button", { name: "Overwrite latest" })
    expect(overwrite).toHaveProperty("disabled", true)
    expect(overwrite.textContent).toContain("Loading latest")

    // Retrying from inside the review re-attempts the paused refresh;
    // it stays paused until connectivity returns.
    await user.click(screen.getByRole("button", { name: "Retry" }))
    expect(screen.getByText(/loading the latest version is paused/)).toBeTruthy()

    await act(async () => {
        onlineManager.setOnline(true)
    })
    await waitFor(() => expect(screen.queryByText(/loading the latest version is paused/)).toBeNull())
    expect(screen.getByRole("button", { name: "Overwrite latest" })).toHaveProperty("disabled", false)
})

it("routes a termination revision bump through the generic conflict review", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    mocks.workflow = containerWorkflow({ build_status: "STARTED" })
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    const name = await screen.findByLabelText("Name")
    expect(screen.queryByText(/will reactivate it/)).toBeNull()
    await act(async () => {
        fireEvent.change(name, { target: { value: "My local edit" } })
    })

    // Termination bumps config_revision like a configuration change,
    // so a dirty editor gets the ordinary conflict notice alongside
    // the reactivation warning: saving must not silently reactivate
    // the workflow, and no termination-specific flow is needed.
    const latest = containerWorkflow({
        build_status: "COMPLETED",
        terminated_at: "2026-01-06T00:00:00Z",
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    mocks.workflow = latest
    refuseStaleSaves(latest, 3)
    await poll()

    expect(screen.getByText(/This workflow is terminated\. Saving your changes will reactivate it\./)).toBeTruthy()
    expect(screen.getByText(/changed elsewhere while you were editing/)).toBeTruthy()
    expect(screen.getByLabelText("Name")).toHaveProperty("value", "My local edit")

    // The stale save is refused and reviewed like any other conflict,
    // with the reactivation warning still up; only the explicit
    // overwrite resubmits, against the termination revision.
    await user.click(saveButton())
    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()
    // During the review the warning lives inside the comparison's
    // scroll region, not in a separate fixed-height banner that
    // would take height from the comparison on short viewports.
    const warnings = screen.getAllByText(/This workflow is terminated\. Saving your changes will reactivate it\./)
    expect(warnings).toHaveLength(1)
    expect(warnings[0].closest(".overflow-y-auto")).toBeTruthy()
    expect(mocks.updateCalls).toHaveLength(1)
    expect(JSON.parse(String(mocks.updateCalls[0].init?.body)).expected_config_revision).toBe(1)
    expect(onOpenChange).not.toHaveBeenCalled()

    await user.click(screen.getByRole("button", { name: "Overwrite latest" }))
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(2))
    expect(JSON.parse(String(mocks.updateCalls[1].init?.body))).toMatchObject({
        name: "My local edit",
        expected_config_revision: 2,
    })
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
})

it("adopts the returned revision so consecutive saves do not conflict with themselves", async () => {
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        const submitted = JSON.parse(String(init?.body))
        const produced = submitted.expected_config_revision + 1
        mocks.workflow = containerWorkflow({
            name: submitted.name,
            updated_at: `2026-01-0${5 + produced}T00:00:00Z`,
            config_revision: produced,
        })
        return { ok: true, status: 200, json: async () => ({ config_revision: produced }) }
    })
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    const name = await screen.findByLabelText("Name")
    await act(async () => {
        fireEvent.change(name, { target: { value: "First rename" } })
    })
    await user.click(saveButton())
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    // The harness keeps the dialog mounted after the close callback;
    // a consecutive edit from this snapshot must expect the revision
    // the first save returned, not the one it loaded.
    await waitFor(() => expect(mocks.fetchApiJson.mock.calls.length).toBeGreaterThanOrEqual(2))
    await act(async () => {
        fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Second rename" } })
    })
    await user.click(saveButton())

    await waitFor(() => expect(mocks.updateCalls).toHaveLength(2))
    expect(mocks.updateCalls.map((call) => JSON.parse(String(call.init?.body)).expected_config_revision)).toEqual([1, 2])
    expect(mocks.updateCalls.map((call) => JSON.parse(String(call.init?.body)).name)).toEqual(["First rename", "Second rename"])
    expect(screen.queryByText(/changed elsewhere while you were editing/)).toBeNull()
})

it("reviews a refused save whose edits already match the latest version", async () => {
    // Convergent edits: the other editor saved the same rename
    // (revision 2), so no field differs. The save is still refused
    // against the stale revision and overwriting is still explicit.
    const latest = containerWorkflow({
        name: "My rename",
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    refuseStaleSaves(latest, 3)
    const user = userEvent.setup()
    const { onOpenChange } = renderDialog()
    const name = await screen.findByLabelText("Name")
    await act(async () => {
        fireEvent.change(name, { target: { value: "My rename" } })
    })

    await user.click(saveButton())

    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()
    expect(screen.getByText("The latest version matches your edits in every field shown here.")).toBeTruthy()
    expect(mocks.updateCalls).toHaveLength(1)

    await user.click(screen.getByRole("button", { name: "Overwrite latest" }))
    await waitFor(() => expect(mocks.updateCalls).toHaveLength(2))
    expect(JSON.parse(String(mocks.updateCalls[1].init?.body)).expected_config_revision).toBe(2)
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
})

it("does not flag a configuration change when the latest container payload only differs in key order", async () => {
    // Convergent edits again, but the other editor's save stored the
    // same container payload reserialized in a different key order
    // than this form submits. Semantically the configuration matches,
    // so the review must not claim it changed elsewhere.
    const latest = containerWorkflow({
        name: "My rename",
        payload: '{"timeout":"30s","env":{"MODE":"prod"},"cmd":["sh","-c","echo hi"],"image":"alpine:latest"}',
        updated_at: "2026-01-06T00:00:00Z",
        config_revision: 2,
    })
    refuseStaleSaves(latest, 3)
    const user = userEvent.setup()
    renderDialog()
    const name = await screen.findByLabelText("Name")
    await act(async () => {
        fireEvent.change(name, { target: { value: "My rename" } })
    })

    await user.click(saveButton())

    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()
    expect(screen.queryByText("Latest: Changed elsewhere")).toBeNull()
    expect(screen.getByText("The latest version matches your edits in every field shown here.")).toBeTruthy()
})

it("never pairs the pre-save schedule with the revision a save produced while its refresh is pending", async () => {
    // The server's stored revision moves to 2 when the schedule save
    // lands; a later save expecting anything else is refused, exactly
    // like the optimistic-concurrency guard.
    let storedRevision = 1
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.updateCalls.push({ url, init })
        const submitted = JSON.parse(String(init?.body))
        if (submitted.expected_config_revision !== storedRevision) {
            throw Object.assign(new Error("failed to update workflow: configuration changed"), { status: 409 })
        }
        storedRevision += 1
        mocks.workflow = containerWorkflow({
            name: submitted.name,
            schedule: submitted.schedule,
            updated_at: "2026-01-06T00:00:00Z",
            config_revision: storedRevision,
        })
        return { ok: true, status: 200, json: async () => ({ config_revision: storedRevision }) }
    })
    const user = userEvent.setup()
    const { onOpenChange, queryClient, rerender } = renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")
    await act(async () => {
        fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "0 9 * * *" } })
    })

    // Hold the post-save refresh in its cancellation phase, before the
    // invalidation (and its GET) starts: the detail cache is what a
    // reopened editor initializes from in this window.
    const refreshHeld = Promise.withResolvers<void>()
    const cancelQueries = queryClient.cancelQueries.bind(queryClient)
    vi.spyOn(queryClient, "cancelQueries").mockImplementationOnce(async (...args) => {
        await cancelQueries(...args)
        await refreshHeld.promise
    })
    await user.click(saveButton())
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(JSON.parse(String(mocks.updateCalls[0].init?.body))).toMatchObject({
        schedule: { cron_expression: "0 9 * * *" },
        expected_config_revision: 1,
    })
    onOpenChange.mockClear()

    // Reopen the editor while the refresh is still pending. It may
    // show the consistent pre-save snapshot, but it must not pair
    // that snapshot's schedule with the revision the save produced.
    // Separate acts so the closed state commits and the editor truly
    // remounts, but no timer runs between them: the cached detail
    // query (kept alive by the details page in the real app) must
    // survive the close/reopen.
    act(() => {
        rerender(
            <QueryClientProvider client={queryClient}>
                <UpdateWorkflowDialog workflowId="w1" open={false} onOpenChange={onOpenChange} />
            </QueryClientProvider>,
        )
    })
    act(() => {
        rerender(
            <QueryClientProvider client={queryClient}>
                <UpdateWorkflowDialog workflowId="w1" open onOpenChange={onOpenChange} />
            </QueryClientProvider>,
        )
    })
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")
    expect(screen.getByLabelText("Cron expression")).toHaveProperty("value", "*/15 * * * *")

    // A name-only edit from this snapshot must carry the snapshot's
    // own revision, so the server refuses it for review instead of
    // silently restoring the old schedule over the saved one.
    await act(async () => {
        fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Renamed from stale snapshot" } })
    })
    await user.click(saveButton())

    expect(await screen.findByText(/Your save was not applied/)).toBeTruthy()
    expect(mocks.updateCalls).toHaveLength(2)
    expect(JSON.parse(String(mocks.updateCalls[1].init?.body))).toMatchObject({
        schedule: { cron_expression: "*/15 * * * *" },
        expected_config_revision: 1,
    })
    expect(screen.getByText(/Latest: 0 9 \* \* \*/)).toBeTruthy()
    expect(onOpenChange).not.toHaveBeenCalled()

    await act(async () => {
        refreshHeld.resolve()
    })
})

it("resubmits an API-created heartbeat payload byte for byte on a schedule-only edit", async () => {
    // The API accepts a heartbeat payload carrying only an endpoint;
    // the defaults the form displays for the missing fields (200, no
    // headers) must not materialize into the stored payload when only
    // the schedule changes.
    const payload = '{"endpoint":"https://example.com"}'
    mocks.workflow = heartbeatWorkflow({ payload })
    const user = userEvent.setup()
    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")
    expect(screen.getByLabelText("Endpoint URL")).toHaveProperty("value", "https://example.com")
    expect(screen.getByLabelText("Expected Status Code")).toHaveProperty("value", "200")
    expect(screen.queryByLabelText("Header 1 name")).toBeNull()

    await act(async () => {
        fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "*/10 * * * *" } })
    })
    await user.click(saveButton())

    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(body.schedule.cron_expression).toBe("*/10 * * * *")
    expect(body.payload).toBe(payload)
})

it("passes heartbeat header arrays through a schedule-only edit unchanged", async () => {
    // Stored header values may be arrays of strings. They expand to
    // one form row per value instead of failing schema validation,
    // and the untouched payload round-trips exactly.
    const payload = JSON.stringify({
        endpoint: "https://example.com/health",
        headers: { Accept: ["application/json", "text/plain"], "X-Token": "secret" },
    })
    mocks.workflow = heartbeatWorkflow({ payload })
    const user = userEvent.setup()
    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")
    expect(screen.getByLabelText("Header 1 name")).toHaveProperty("value", "Accept")
    expect(screen.getByLabelText("Header 1 value")).toHaveProperty("value", "application/json")
    expect(screen.getByLabelText("Header 2 name")).toHaveProperty("value", "Accept")
    expect(screen.getByLabelText("Header 2 value")).toHaveProperty("value", "text/plain")
    expect(screen.getByLabelText("Header 3 name")).toHaveProperty("value", "X-Token")
    expect(screen.getByLabelText("Header 3 value")).toHaveProperty("value", "secret")

    await act(async () => {
        fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "*/10 * * * *" } })
    })
    await user.click(saveButton())

    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(body.schedule.cron_expression).toBe("*/10 * * * *")
    expect(body.payload).toBe(payload)
})

it("serializes a replacement only when the heartbeat configuration changes, keeping header arrays", async () => {
    const payload = JSON.stringify({
        endpoint: "https://example.com/health",
        headers: { Accept: ["application/json", "text/plain"] },
    })
    mocks.workflow = heartbeatWorkflow({ payload })
    const user = userEvent.setup()
    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "API heartbeat")

    await act(async () => {
        fireEvent.change(screen.getByLabelText("Endpoint URL"), { target: { value: "https://example.com/healthz" } })
    })
    await user.click(saveButton())

    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const firstBody = JSON.parse(String(mocks.updateCalls[0].init?.body))
    // The configuration changed, so the form values serialize: the
    // displayed default status code materializes, and the repeated
    // Accept rows go back as an array rather than collapsing.
    expect(JSON.parse(firstBody.payload)).toEqual({
        endpoint: "https://example.com/healthz",
        expected_status_code: 200,
        headers: { Accept: ["application/json", "text/plain"] },
    })

    // A consecutive schedule-only save preserves the payload the first
    // save wrote, not the one originally loaded.
    await act(async () => {
        fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "*/10 * * * *" } })
    })
    await user.click(saveButton())

    await waitFor(() => expect(mocks.updateCalls).toHaveLength(2))
    const secondBody = JSON.parse(String(mocks.updateCalls[1].init?.body))
    expect(secondBody.schedule.cron_expression).toBe("*/10 * * * *")
    expect(secondBody.payload).toBe(firstBody.payload)
    expect(secondBody.expected_config_revision).toBe(2)
})

it("serializes a replacement when the container configuration changes", async () => {
    const user = userEvent.setup()
    renderDialog()
    expect(await screen.findByLabelText("Name")).toHaveProperty("value", "Nightly container")

    await act(async () => {
        fireEvent.change(screen.getByLabelText("Image"), { target: { value: "ubuntu:24.04" } })
    })
    await user.click(saveButton())

    await waitFor(() => expect(mocks.updateCalls).toHaveLength(1))
    const body = JSON.parse(String(mocks.updateCalls[0].init?.body))
    expect(JSON.parse(body.payload)).toEqual({
        image: "ubuntu:24.04",
        cmd: ["sh", "-c", "echo hi"],
        env: { MODE: "prod" },
        timeout: "30s",
    })
})
