// @vitest-environment jsdom
/**
 * Mounted create-wizard tests use real form validation and UI components;
 * only transport, navigation, toast and preview-worker boundaries are mocked.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import { CreateWorkflowDialog } from "./create-workflow-dialog"
import { browserTimezone } from "./cron-schedule"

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
    back: vi.fn(),
    createCalls: [] as { url: string, init: RequestInit | undefined }[],
    holdCreate: false,
    releaseCreate: null as null | (() => void),
}))

vi.mock("next/navigation", () => ({
    usePathname: () => "/",
    useRouter: () => ({ push: mocks.push, replace: mocks.replace, back: mocks.back }),
    useSearchParams: () => new URLSearchParams(),
}))

vi.mock("sonner", () => ({ toast: mocks.toast, Toaster: () => null }))

vi.mock("@/lib/api/client", () => ({
    fetchApi: mocks.fetchApi,
    fetchApiJson: mocks.fetchApiJson,
    createIdempotencyKey: () => "idempotency-key",
}))

function renderDialog() {
    const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    })
    const user = userEvent.setup()
    const onOpenChange = vi.fn()
    const view = render(
        <QueryClientProvider client={queryClient}>
            <CreateWorkflowDialog open onOpenChange={onOpenChange} />
        </QueryClientProvider>,
    )
    return { ...view, user, onOpenChange }
}

const nextButton = () => screen.getByRole("button", { name: /Next|Create workflow|Creating/ })
const submitButton = () => screen.getByRole("button", { name: /Create workflow|Creating/ })
const previousButton = () => screen.queryByRole("button", { name: "Previous" })
const cancelButton = () => screen.queryByRole("button", { name: "Cancel" })
const nameField = () => screen.getByLabelText("Name") as HTMLInputElement
const kindSelect = () => screen.getByRole("combobox")
const endpointField = () => screen.getByLabelText("Endpoint URL") as HTMLInputElement
const statusCodeField = () => screen.getByLabelText("Expected Status Code") as HTMLInputElement
const heartbeatTimeoutField = () => screen.getByPlaceholderText("10s") as HTMLInputElement
const headerKeyField = () => screen.getByPlaceholderText("Header name") as HTMLInputElement
const headerValueField = () => screen.getByPlaceholderText("Value") as HTMLInputElement
const imageField = () => screen.getByLabelText("Image") as HTMLInputElement
const commandField = () => screen.getAllByPlaceholderText("sh -c 'echo hello'") as HTMLInputElement[]
const envField = () => screen.getAllByPlaceholderText("MY_ENV=VALUE") as HTMLInputElement[]
const containerTimeoutField = () => screen.getByPlaceholderText("30s") as HTMLInputElement
const cronField = () => screen.getByLabelText("Cron expression") as HTMLInputElement
const presetSelect = () => screen.getByLabelText("Schedule preset")
const timezoneSelect = () => screen.getByLabelText("Timezone")
// Create defaults the timezone to the browser's IANA zone in
// canonical catalog form. Expectations use the same canonicalization
// rather than the raw Intl name: under TZ=Asia/Calcutta Intl reports
// the alias Asia/Calcutta while the dialog (and the server) use
// Asia/Kolkata, so a raw-Intl fixture fails on alias zones only.
const failuresField = () => screen.getByLabelText("Max consecutive failures allowed") as HTMLInputElement
const retainLogsSwitch = () => screen.getByRole("switch", { name: "Retain logs" })
const settingsGroup = () => screen.getByRole("group", { name: "Workflow settings" })
const currentStep = () => screen.getByText(/^Step \d of \d$/)
const stepHeading = () => screen.getByRole("heading", { level: 3 })

/** All three step panels stay mounted; the hidden one marks a later step. */
const shownNow = (field: HTMLElement) => expect(field.closest("[hidden]")).toBeNull()
const shownLater = (field: HTMLElement) => expect(field.closest("[hidden]")).not.toBeNull()

/** Applies a value through the input's change handler to exercise validation. */
const type = (field: HTMLInputElement, value: string) =>
    act(() => {
        fireEvent.change(field, { target: { value } })
    })

/** Advances the wizard from wherever it stands to the given step (1-based). */
async function advanceToStep(user: ReturnType<typeof userEvent.setup>, target: 2 | 3) {
    for (let guard = 0; guard < 4; guard++) {
        const from = currentStep().textContent
        if (from === `Step ${target} of 3`) return
        await user.click(nextButton())
        await waitFor(() => expect(currentStep().textContent).not.toBe(from))
    }
    expect(currentStep().textContent).toBe(`Step ${target} of 3`)
}

async function chooseKind(user: ReturnType<typeof userEvent.setup>, option: string) {
    await user.click(kindSelect())
    await user.click(await screen.findByRole("option", { name: option }))
}

/** Walks a heartbeat from the first step to the schedule, leaving it untouched. */
async function goToHeartbeatSchedule(user: ReturnType<typeof userEvent.setup>) {
    await advanceToStep(user, 2)
    type(endpointField(), "https://example.com/health")
    await advanceToStep(user, 3)
}

async function fillHeartbeat(user: ReturnType<typeof userEvent.setup>) {
    type(nameField(), "API heartbeat")
    await advanceToStep(user, 2)
    type(endpointField(), "https://example.com/health")
    type(statusCodeField(), "204")
    await user.click(screen.getByRole("button", { name: /Add header/ }))
    type(headerKeyField(), "X-Token")
    type(headerValueField(), "secret")
    type(heartbeatTimeoutField(), "10s")
    await advanceToStep(user, 3)
    type(cronField(), "*/15 * * * *")
    type(failuresField(), "4")
}

async function fillContainer(user: ReturnType<typeof userEvent.setup>) {
    type(nameField(), "Nightly container")
    await chooseKind(user, "Container")
    await advanceToStep(user, 2)
    type(imageField(), "alpine:latest")
    await user.click(screen.getByRole("button", { name: /Add argument/ }))
    type(commandField()[0], "sh")
    await user.click(screen.getByRole("button", { name: /Add variable/ }))
    type(envField()[0], "MODE=prod")
    type(containerTimeoutField(), "30s")
    await advanceToStep(user, 3)
    type(cronField(), "*/15 * * * *")
}

const recordedCreate = () => {
    const call = mocks.createCalls.at(-1)
    if (!call) throw new Error("no create request was sent")
    return call
}
const createBody = () => JSON.parse(String(recordedCreate().init?.body))
const formElement = () => document.querySelector("form") as HTMLFormElement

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
/** `scrollTo` is stubbed for the same reason and has to be undone with them. */
const originalScrollToDescriptor = Object.getOwnPropertyDescriptor(Element.prototype, "scrollTo")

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
    if (!Element.prototype.scrollTo) {
        Element.prototype.scrollTo = () => {}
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
    if (originalScrollToDescriptor) {
        Object.defineProperty(Element.prototype, "scrollTo", originalScrollToDescriptor)
    } else {
        Reflect.deleteProperty(Element.prototype, "scrollTo")
    }
}

beforeEach(() => {
    mocks.createCalls = []
    mocks.holdCreate = false
    mocks.releaseCreate = null
    mocks.push.mockClear()
    mocks.back.mockClear()
    mocks.replace.mockClear()
    mocks.toast.error.mockClear()
    mocks.toast.success.mockClear()
    mocks.toast.warning.mockClear()
    mocks.fetchApi.mockReset().mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.createCalls.push({ url, init })
        if (mocks.holdCreate) {
            await new Promise<void>((resolve) => {
                mocks.releaseCreate = resolve
            })
        }
        return { ok: true, status: 201 }
    })
    mocks.fetchApiJson.mockReset().mockResolvedValue({ workflows: [] })
    installDomStubs()
})

afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
    restoreDomStubs()
})

it("walks the three steps, marking the current one and the completed ones", async () => {
    const { user } = renderDialog()

    expect(currentStep().textContent).toBe("Step 1 of 3")
    expect(stepHeading().textContent).toBe("Basics")
    expect(screen.getByText("Give your workflow a name and choose how it runs.")).toBeTruthy()
    expect(cancelButton()).toBeTruthy()
    expect(previousButton()).toBeNull()
    // Later steps stay mounted but are not shown yet.
    shownLater(endpointField())
    shownLater(cronField())
    const progress = screen.getByRole("list", { name: "Workflow setup progress" })
    const stepStates = () =>
        within(progress).getAllByRole("listitem").map((item) => item.getAttribute("aria-current"))
    expect(stepStates()).toEqual(["step", null, null])

    type(nameField(), "API heartbeat")
    await user.click(nextButton())

    await waitFor(() => expect(stepHeading().textContent).toBe("Configuration"))
    expect(screen.getByText("Configure the HTTP request to monitor your service.")).toBeTruthy()
    expect(previousButton()).toBeTruthy()
    expect(cancelButton()).toBeNull()
    shownNow(endpointField())
    shownLater(nameField())
    // A step change moves the focus, so a screen reader lands on the new section.
    expect(document.activeElement).toBe(stepHeading())
    expect(stepStates()).toEqual([null, "step", null])
    expect(within(progress).getAllByText("Completed")).toHaveLength(1)

    await user.click(previousButton()!)

    await waitFor(() => expect(stepHeading().textContent).toBe("Basics"))
    expect(previousButton()).toBeNull()
    expect(cancelButton()).toBeTruthy()
    expect(stepStates()).toEqual(["step", null, null])
    expect(nameField()).toHaveProperty("value", "API heartbeat")
})

it("refuses to leave the first step without a usable name", async () => {
    const { user } = renderDialog()

    await user.click(nextButton())

    expect(await screen.findByText("Name must be at least 3 characters")).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 1 of 3")
    expect(mocks.createCalls).toHaveLength(0)

    type(nameField(), "Nightly container")
    await waitFor(() => expect(screen.queryByText("Name must be at least 3 characters")).toBeNull())

    type(nameField(), "x".repeat(51))
    await user.click(nextButton())

    expect(await screen.findByText("Name must be at most 50 characters")).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 1 of 3")
})

it("swaps the configuration and description when the kind changes", async () => {
    const { user } = renderDialog()

    expect(screen.getByText(/monitor the availability of your services/)).toBeTruthy()
    type(nameField(), "Nightly container")

    await chooseKind(user, "Container")

    expect(screen.getByText(/run custom code in a containerized environment/)).toBeTruthy()

    await advanceToStep(user, 2)

    expect(screen.getByText("Container execution")).toBeTruthy()
    expect(screen.getByText("Choose a container image and customize its execution.")).toBeTruthy()
    shownNow(imageField())
    // The heartbeat fields are not part of a container workflow at all.
    expect(screen.queryByLabelText("Endpoint URL")).toBeNull()

    await user.click(previousButton()!)
    await chooseKind(user, "Heartbeat")
    await advanceToStep(user, 2)

    expect(screen.getByText("HTTP request")).toBeTruthy()
    expect(screen.getByText("Configure the HTTP request to monitor your service.")).toBeTruthy()
    shownNow(endpointField())
    expect(screen.queryByLabelText("Image")).toBeNull()
})

it("re-checks a configuration field the user already visited when they come back", async () => {
    // Animation frames may be deferred; field validation must follow the committed step.
    vi.stubGlobal("requestAnimationFrame", vi.fn(() => 0))
    const { user } = renderDialog()
    type(nameField(), "API heartbeat")
    await advanceToStep(user, 2)
    await user.click(endpointField())
    type(endpointField(), "not a url")
    expect(await screen.findByText("Invalid URL")).toBeTruthy()

    // Leaving by button blurs the endpoint, so the wizard knows it was visited.
    await user.click(previousButton()!)
    await waitFor(() => expect(stepHeading().textContent).toBe("Basics"))
    // The basics step has no rule for the endpoint, so it drops the complaint.
    // Wait for revalidation rather than the heading, which changes before it completes.
    await waitFor(() => expect(screen.queryByText("Invalid URL")).toBeNull())

    await user.click(nextButton())
    await waitFor(() => expect(stepHeading().textContent).toBe("Configuration"))

    // Arriving at the configuration step runs those rules for the visited field again.
    expect(await screen.findByText("Invalid URL")).toBeTruthy()
    expect(endpointField()).toHaveProperty("value", "not a url")
})

it("keeps a rejected heartbeat configuration out of the request", async () => {
    const { user } = renderDialog()
    type(nameField(), "API heartbeat")

    await advanceToStep(user, 2)
    // An empty endpoint and a malformed one are both not a URL.
    await user.click(nextButton())
    expect(await screen.findByText("Invalid URL")).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 2 of 3")
    expect(mocks.createCalls).toHaveLength(0)

    type(endpointField(), "not a url")
    await user.click(nextButton())
    expect(await screen.findByText("Invalid URL")).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 2 of 3")

    // A header still needs its name before it can be sent.
    type(endpointField(), "https://example.com/health")
    await user.click(screen.getByRole("button", { name: /Add header/ }))
    await user.click(nextButton())

    expect(await screen.findByText("Header key is required")).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 2 of 3")

    type(headerKeyField(), "X-Token")
    type(headerValueField(), "secret")
    await advanceToStep(user, 3)
    // A heartbeat emits no job logs, so it has no retention choice.
    expect(screen.queryByRole("switch", { name: "Retain logs" })).toBeNull()

    await user.click(nextButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(createBody()).toEqual({
        name: "API heartbeat",
        kind: "HEARTBEAT",
        payload: JSON.stringify({
            endpoint: "https://example.com/health",
            expected_status_code: 200,
            headers: { "X-Token": "secret" },
        }),
        schedule: { cron_expression: "*/5 * * * *", timezone: browserTimezone() },
        max_consecutive_job_failures_allowed: 3,
        log_retention: false,
    })
})

it("refuses a heartbeat timeout longer than five minutes and an out-of-range status code", async () => {
    const { user } = renderDialog()
    type(nameField(), "API heartbeat")

    await advanceToStep(user, 2)
    type(endpointField(), "https://example.com/health")
    type(heartbeatTimeoutField(), "6m")

    await user.click(nextButton())

    expect(
        await screen.findByText(/Timeout must be a valid duration .e.g., '30s', '1m'. max up to 5 minutes/),
    ).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 2 of 3")

    type(heartbeatTimeoutField(), "nonsense")
    await user.click(nextButton())
    expect(
        await screen.findByText(/Timeout must be a valid duration .e.g., '30s', '1m'. max up to 5 minutes/),
    ).toBeTruthy()

    type(heartbeatTimeoutField(), "30s")
    type(statusCodeField(), "99")

    await user.click(nextButton())

    expect(await screen.findByText(/expected number to be >=100/)).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 2 of 3")

    type(statusCodeField(), "600")
    await user.click(nextButton())
    expect(await screen.findByText(/expected number to be <=599/)).toBeTruthy()
})

it("removes a heartbeat header again instead of sending a nameless one", async () => {
    const { user } = renderDialog()
    type(nameField(), "API heartbeat")

    await advanceToStep(user, 2)
    type(endpointField(), "https://example.com/health")
    await user.click(screen.getByRole("button", { name: /Add header/ }))
    type(headerKeyField(), "X-Token")
    type(headerValueField(), "secret")

    await user.click(screen.getByRole("button", { name: "Remove header 1" }))

    expect(screen.queryByPlaceholderText("Header name")).toBeNull()
    await advanceToStep(user, 3)
    await user.click(nextButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(JSON.parse(createBody().payload).headers).toEqual({})
})

it("keeps a rejected container configuration out of the request", async () => {
    const { user } = renderDialog()
    type(nameField(), "Nightly container")
    await chooseKind(user, "Container")

    await advanceToStep(user, 2)
    await user.click(nextButton())

    expect(await screen.findByText("Container image is required")).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 2 of 3")

    type(imageField(), "alpine:latest")
    type(containerTimeoutField(), "2h")

    await user.click(nextButton())

    expect(
        await screen.findByText(/Timeout must be a valid duration .e.g., '30s', '5m'. max up to 1 hour/),
    ).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 2 of 3")

    type(containerTimeoutField(), "5m")
    await advanceToStep(user, 3)
    await user.click(nextButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(createBody()).toMatchObject({
        kind: "CONTAINER",
        payload: JSON.stringify({ image: "alpine:latest", timeout: "5m" }),
    })
})

it("drops the command and variable rows it no longer needs", async () => {
    const { user } = renderDialog()
    type(nameField(), "Nightly container")
    await chooseKind(user, "Container")

    await advanceToStep(user, 2)
    type(imageField(), "alpine:latest")
    await user.click(screen.getByRole("button", { name: /Add argument/ }))
    await user.click(screen.getByRole("button", { name: /Add argument/ }))
    expect(commandField()).toHaveLength(2)
    type(commandField()[0], "sh")
    type(commandField()[1], "-c")

    await user.click(screen.getByRole("button", { name: "Remove command argument 2" }))

    expect(commandField()).toHaveLength(1)

    await user.click(screen.getByRole("button", { name: /Add variable/ }))
    type(envField()[0], "MODE=prod")

    await advanceToStep(user, 3)
    await user.click(nextButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(JSON.parse(createBody().payload)).toEqual({
        image: "alpine:latest",
        cmd: ["sh"],
        env: { MODE: "prod" },
    })
})

it("refuses to create from the schedule step until the schedule is usable", async () => {
    const { user } = renderDialog()
    type(nameField(), "API heartbeat")

    await advanceToStep(user, 2)
    type(endpointField(), "https://example.com/health")
    await advanceToStep(user, 3)

    for (const [expression, message] of [
        ["60 * * * *", /Invalid minute field/],
        ["@every 5m", /@every is not supported/],
        ["0 0 0 * * *", /Seconds are not supported/],
        ["TZ=UTC 0 0 * * *", /timezone field/],
    ] as const) {
        type(cronField(), expression)
        await user.click(nextButton())
        expect(await screen.findByText(message)).toBeTruthy()
        expect(currentStep().textContent).toBe("Step 3 of 3")
        expect(mocks.createCalls).toHaveLength(0)
    }

    type(cronField(), "*/15 * * * *")
    await waitFor(() => expect(screen.queryByText(/timezone field/)).toBeNull())
    expect(screen.getByText(/Runs every 15 minutes/)).toBeTruthy()
    expect(screen.getByText(/Next cron occurrence:/)).toBeTruthy()

    // The API requires at least three allowed failures.
    type(failuresField(), "2")
    await user.click(nextButton())

    expect(await screen.findByText(/expected number to be >=3/)).toBeTruthy()
    expect(currentStep().textContent).toBe("Step 3 of 3")
    expect(mocks.createCalls).toHaveLength(0)

    // Repairing the last complaint makes the same request succeed.
    type(failuresField(), "3")
    await user.click(nextButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(createBody()).toMatchObject({
        schedule: { cron_expression: "*/15 * * * *", timezone: browserTimezone() },
        max_consecutive_job_failures_allowed: 3,
    })
})

it("applies schedule presets and a chosen timezone, and allows a custom expression", async () => {
    const { user } = renderDialog()
    type(nameField(), "API heartbeat")
    await goToHeartbeatSchedule(user)

    // The five-minute default is the Every 5 minutes preset, in the
    // browser timezone.
    expect(presetSelect().textContent).toContain("Every 5 minutes")
    expect(timezoneSelect().textContent).toContain(browserTimezone())

    await user.click(presetSelect())
    await user.click(await screen.findByRole("option", { name: "Daily" }))
    expect(cronField()).toHaveProperty("value", "0 0 * * *")
    expect(screen.getByText(/Runs daily at 00:00/)).toBeTruthy()

    await user.click(timezoneSelect())
    await user.click(await screen.findByRole("option", { name: "Europe/London" }))
    expect(timezoneSelect().textContent).toContain("Europe/London")
    expect(screen.getByText(/Europe\/London\)\. Next cron occurrence:/)).toBeTruthy()

    await user.click(presetSelect())
    await user.click(await screen.findByRole("option", { name: "Custom" }))
    type(cronField(), "0 9 * * MON-FRI")
    expect(presetSelect().textContent).toContain("Custom")
    expect(screen.getByText(/Runs weekdays at 09:00/)).toBeTruthy()

    await user.click(submitButton())
    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(createBody()).toMatchObject({
        schedule: { cron_expression: "0 9 * * MON-FRI", timezone: "Europe/London" },
    })
})

it("sends the heartbeat request the API expects and closes on success", async () => {
    mocks.holdCreate = true
    const { user, onOpenChange } = renderDialog()

    await fillHeartbeat(user)
    await user.click(submitButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    const { url, init } = recordedCreate()
    expect(url).toBe("/workflows")
    expect(init?.method).toBe("POST")
    expect((init?.headers as Record<string, string>)["Idempotency-Key"]).toBe("idempotency-key")
    expect(createBody()).toEqual({
        name: "API heartbeat",
        kind: "HEARTBEAT",
        payload: JSON.stringify({
            endpoint: "https://example.com/health",
            expected_status_code: 204,
            headers: { "X-Token": "secret" },
            timeout: "10s",
        }),
        schedule: { cron_expression: "*/15 * * * *", timezone: browserTimezone() },
        max_consecutive_job_failures_allowed: 4,
        // A heartbeat emits no job logs, so retention is not its choice.
        log_retention: false,
    })
    expect(onOpenChange).not.toHaveBeenCalled()

    await act(async () => {
        mocks.releaseCreate?.()
    })

    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(mocks.toast.success).toHaveBeenCalledWith("Workflow created")
})

it("refuses to create with an emptied cron expression instead of sending none", async () => {
    const { user } = renderDialog()
    type(nameField(), "API heartbeat")

    await goToHeartbeatSchedule(user)
    // The form starts at the five-minute default, which is what a create sends.
    expect(cronField()).toHaveProperty("value", "*/5 * * * *")

    type(cronField(), "")

    expect(await screen.findByText("Cron expression is required")).toBeTruthy()
    await user.click(submitButton())

    expect(currentStep().textContent).toBe("Step 3 of 3")
    // The API validates the expression as required, so a body without the
    // field would be rejected with nothing in the form to point at.
    expect(mocks.createCalls).toHaveLength(0)

    // Repairing the field clears the complaint and the create goes through.
    type(cronField(), "*/15 * * * *")
    await waitFor(() => expect(screen.queryByText("Cron expression is required")).toBeNull())

    await user.click(submitButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(createBody()).toMatchObject({ schedule: { cron_expression: "*/15 * * * *" } })
})

it("sends the untouched five-minute default and browser timezone without the user setting them", async () => {
    const { user } = renderDialog()
    type(nameField(), "API heartbeat")

    await goToHeartbeatSchedule(user)
    await user.click(submitButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(createBody()).toMatchObject({
        schedule: { cron_expression: "*/5 * * * *", timezone: browserTimezone() },
    })
})

it("sends the container request the API expects, honouring the log-retention switch", async () => {
    const { user } = renderDialog()

    await fillContainer(user)
    // Only a container workflow keeps logs, so the switch belongs to its step.
    expect(retainLogsSwitch().getAttribute("data-state")).toBe("checked")

    await user.click(retainLogsSwitch())
    await user.click(submitButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(createBody()).toEqual({
        name: "Nightly container",
        kind: "CONTAINER",
        payload: JSON.stringify({
            image: "alpine:latest",
            cmd: ["sh"],
            env: { MODE: "prod" },
            timeout: "30s",
        }),
        schedule: { cron_expression: "*/15 * * * *", timezone: browserTimezone() },
        max_consecutive_job_failures_allowed: 3,
        log_retention: false,
    })
})

it("keeps log retention on by default for a container workflow", async () => {
    const { user } = renderDialog()

    await fillContainer(user)
    await user.click(submitButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(createBody()).toMatchObject({ kind: "CONTAINER", log_retention: true })
})

it("locks the dialog while the create is in flight", async () => {
    mocks.holdCreate = true
    const { user, onOpenChange } = renderDialog()

    await fillContainer(user)
    await user.click(submitButton())

    await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
    expect(await screen.findByRole("button", { name: /Creating/ })).toHaveProperty("disabled", true)
    expect(previousButton()).toHaveProperty("disabled", true)
    expect(settingsGroup()).toHaveProperty("disabled", true)
    expect(screen.getByText("Creating…")).toBeTruthy()

    // Neither the escape key nor a resubmit may abandon or duplicate a create.
    await user.keyboard("{Escape}")
    expect(onOpenChange).not.toHaveBeenCalled()
    await act(async () => {
        fireEvent.submit(formElement())
    })
    expect(mocks.createCalls).toHaveLength(1)
    expect(onOpenChange).not.toHaveBeenCalled()

    await act(async () => {
        mocks.releaseCreate?.()
    })

    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))

    // The same submit succeeds once the in-flight guard clears.
    mocks.holdCreate = false
    await act(async () => {
        fireEvent.submit(formElement())
    })

    await waitFor(() => expect(mocks.createCalls).toHaveLength(2))
})

it("keeps the dialog and its values when the create is rejected, and retries on request", async () => {
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        mocks.createCalls.push({ url, init })
        if (mocks.createCalls.length === 1) {
            throw new Error("failed to create workflow: 422 invalid")
        }
        return { ok: true, status: 201 }
    })
    const { user, onOpenChange } = renderDialog()

    await fillHeartbeat(user)
    await user.click(submitButton())

    await waitFor(() =>
        expect(mocks.toast.error).toHaveBeenCalledWith("failed to create workflow: 422 invalid"),
    )
    expect(onOpenChange).not.toHaveBeenCalled()
    // Everything the user typed is still on screen for another attempt.
    expect(currentStep().textContent).toBe("Step 3 of 3")
    expect(cronField()).toHaveProperty("value", "*/15 * * * *")
    expect(failuresField()).toHaveProperty("value", "4")
    expect(settingsGroup()).toHaveProperty("disabled", false)
    expect(screen.getByRole("button", { name: "Create workflow" })).toHaveProperty("disabled", false)

    await user.click(screen.getByRole("button", { name: "Create workflow" }))

    await waitFor(() => expect(mocks.createCalls).toHaveLength(2))
    // The retry has to send exactly what the rejected attempt sent.
    expect(JSON.parse(String(mocks.createCalls[1].init?.body))).toEqual(
        JSON.parse(String(mocks.createCalls[0].init?.body)),
    )
    expect(JSON.parse(String(mocks.createCalls[0].init?.body))).toMatchObject({
        name: "API heartbeat",
        kind: "HEARTBEAT",
        schedule: { cron_expression: "*/15 * * * *", timezone: browserTimezone() },
        max_consecutive_job_failures_allowed: 4,
    })
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(mocks.toast.success).toHaveBeenCalledWith("Workflow created")
})

it("closes without creating when the first step is cancelled", async () => {
    const { user, onOpenChange } = renderDialog()

    await user.click(cancelButton()!)

    expect(onOpenChange).toHaveBeenCalledWith(false)
    expect(mocks.createCalls).toHaveLength(0)
})

it("closes on escape once the dialog is idle", async () => {
    const { user, onOpenChange } = renderDialog()

    await user.keyboard("{Escape}")

    expect(onOpenChange).toHaveBeenCalledWith(false)
    expect(mocks.createCalls).toHaveLength(0)
})

it("renders nothing and fetches nothing while the dialog is closed", () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
        <QueryClientProvider client={queryClient}>
            <CreateWorkflowDialog open={false} onOpenChange={vi.fn()} />
        </QueryClientProvider>,
    )
    expect(screen.queryByText("Create new workflow")).toBeNull()
    expect(mocks.fetchApiJson).not.toHaveBeenCalled()
})

it("groups optional headers without fabricating a field label or accessible ID", async () => {
    const { user } = renderDialog()
    type(nameField(), "Heartbeat headers")
    await advanceToStep(user, 2)
    const headers = screen.getByRole("group", { name: /Headers \(optional\)/ })
    expect(headers.tagName).toBe("FIELDSET")
    expect(headers.querySelector("legend")?.textContent).toContain("Headers (optional)")
    await user.click(screen.getByRole("button", { name: /Add header/ }))
    const name = screen.getByLabelText("Header 1 name")
    const value = screen.getByLabelText("Header 1 value")
    expect(name.id).toBeTruthy()
    expect(value.id).toBeTruthy()
    expect(name.id).not.toBe(value.id)
    expect(headers.contains(name)).toBe(true)
    expect(headers.contains(value)).toBe(true)
    expect(document.querySelector('[for^="undefined-"], [id^="undefined-"]')).toBeNull()
})

it("canonicalizes a browser timezone alias to the stored catalog name", async () => {
    // Intl may report an alias spelling (Asia/Calcutta) for the
    // browser zone; the picker and the submitted schedule must use
    // the canonical catalog name (Asia/Kolkata) the server stores.
    const original = Intl.DateTimeFormat
    ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = function (
        locales?: string | string[],
        options?: Intl.DateTimeFormatOptions,
    ) {
        const formatter = new original(locales, options)
        if (!locales && !options) {
            const resolvedOptions = formatter.resolvedOptions.bind(formatter)
            formatter.resolvedOptions = () => ({ ...resolvedOptions(), timeZone: "Asia/Calcutta" })
        }
        return formatter
    }
    try {
        const { user } = renderDialog()
        type(nameField(), "API heartbeat")
        await goToHeartbeatSchedule(user)

        expect(timezoneSelect().textContent).toContain("Asia/Kolkata")
        expect(timezoneSelect().textContent).not.toContain("Asia/Calcutta")

        await user.click(submitButton())
        await waitFor(() => expect(mocks.createCalls).toHaveLength(1))
        expect(createBody()).toMatchObject({ schedule: { timezone: "Asia/Kolkata" } })
    } finally {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
    }
})

it("explains the AND and OR day rules for typed cron expressions", async () => {
    const { user } = renderDialog()
    type(nameField(), "API heartbeat")
    await goToHeartbeatSchedule(user)

    // A starred day-of-month field makes both day fields have to match.
    await user.clear(cronField())
    await user.type(cronField(), "0 0 */2 * MON")
    expect(screen.getByText(
        /Day rule: both the day-of-month and day-of-week must match \(AND\), because one field starts with \*\./,
    )).toBeTruthy()
    expect(screen.queryByText(/Day rule: either/)).toBeNull()

    // Both day fields restricted: either one matching is enough.
    await user.clear(cronField())
    await user.type(cronField(), "0 0 1 * MON")
    expect(screen.getByText(
        /Day rule: either the day-of-month or the day-of-week matching is enough \(OR\), because both fields are restricted\./,
    )).toBeTruthy()
    expect(screen.queryByText(/Day rule: both/)).toBeNull()
})
