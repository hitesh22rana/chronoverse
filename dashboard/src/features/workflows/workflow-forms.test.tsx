// @vitest-environment jsdom

import { useForm, useFormState, useWatch } from "react-hook-form"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { Form } from "@/components/ui/form"
import { WorkflowActionDialog } from "./workflow-action-dialog"
import type { Workflow } from "./types"
import { ContainerListField, WorkflowNumberField, WorkflowScheduleFields } from "./workflow-form-fields"

// The preview hook is the WebAssembly worker boundary: form tests
// drive its states directly, and the hook, client and worker have
// their own tests. The default mock answers like a successful
// preview, with a no-occurrence error for the all-gap Sydney case.
const previewMock = vi.hoisted(() => vi.fn())
vi.mock("./use-schedule-preview", () => ({ useSchedulePreview: previewMock }))

function mockPreview(expression: string | null, timezone: string, after: Date) {
    if (!expression) return { status: "idle" }
    if (expression.includes("*/100")) {
        return { status: "error", errorKind: "no_occurrence", message: "never" }
    }
    const next = new Date(after)
    if (expression === "*/15 * * * *") {
        next.setUTCSeconds(0, 0)
        do {
            next.setUTCMinutes(next.getUTCMinutes() + 1)
        } while (next.getUTCMinutes() % 15 !== 0)
    } else {
        next.setUTCDate(next.getUTCDate() + 1)
    }
    return { status: "success", next, timezone, nextOffsetSeconds: 0 }
}

beforeEach(() => {
    previewMock.mockReset()
    previewMock.mockImplementation(mockPreview)
})

afterEach(() => {
    cleanup()
    vi.useRealTimers()
})

it.each([
    ["cmd", "Command argument", "Add argument", "two"],
    ["env", "Environment variable", "Add variable", "TWO=2"],
] as const)("labels %s fields and keeps edited values paired with stable rows", async (name, label, addLabel, secondValue) => {
    const user = userEvent.setup()
    function Harness() {
        const form = useForm({ defaultValues: { containerPayload: {
            cmd: ["one", "two"], cmdIds: ["cmd-first", "cmd-second"],
            env: ["ONE=1", "TWO=2"], envIds: ["env-first", "env-second"],
        } } })
        const values = useWatch({ control: form.control, name: `containerPayload.${name}` })
        const ids = useWatch({ control: form.control, name: `containerPayload.${name}Ids` })
        return <Form {...form}><ContainerListField name={name}
            values={values}
            ids={ids} /></Form>
    }
    render(<Harness />)
    const first = screen.getByRole("textbox", { name: `${label} 1` })
    const second = screen.getByRole("textbox", { name: `${label} 2` })
    await user.type(second, "-edited")
    await user.click(screen.getByRole("button", { name: addLabel }))
    expect(screen.getAllByRole("textbox")).toHaveLength(3)
    expect(screen.getByRole("textbox", { name: `${label} 2` })).toBe(second)
    await user.click(screen.getByRole("button", { name: `Remove ${label.toLowerCase()} 1` }))
    expect(screen.getAllByRole("textbox")).toHaveLength(2)
    expect(screen.getByRole("textbox", { name: `${label} 1` })).toBe(second)
    expect((second as HTMLInputElement).value).toBe(`${secondValue}-edited`)
    expect(document.body.contains(first)).toBe(false)
    expect((screen.getByRole("textbox", { name: `${label} 2` }) as HTMLInputElement).value).toBe("")
})

it.each([
    ["heartbeatPayload.expectedStatusCode", 100, 599],
    ["maxConsecutiveJobFailuresAllowed", 3, undefined],
] as const)("submits %s as a number or an empty value within its input bounds", async (name, min, max) => {
    const user = userEvent.setup()
    const onSubmit = vi.fn()
    function Harness() {
        const form = useForm()
        return <Form {...form}><form noValidate onSubmit={form.handleSubmit(onSubmit)}>
            <WorkflowNumberField name={name} />
            <button type="submit">Save</button>
        </form></Form>
    }
    render(<Harness />)
    const input = screen.getByRole("spinbutton") as HTMLInputElement
    expect(input.min).toBe(String(min))
    expect(input.max).toBe(max === undefined ? "" : String(max))
    expect(input.value).toBe("")
    await user.type(input, "200")
    await user.clear(input)
    await user.click(screen.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce())
    const submittedValue = () => name.split(".").reduce((value, key) => value[key], onSubmit.mock.calls[0][0])
    expect(submittedValue()).toBe("")
    onSubmit.mockClear()
    await user.type(input, "200")
    await user.click(screen.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce())
    expect(submittedValue()).toBe(200)
})

it("requires the exact workflow name before confirming a destructive action", async () => {
    const user = userEvent.setup()
    const onConfirm = vi.fn()
    const onOpenChange = vi.fn()
    render(<WorkflowActionDialog workflow={{ name: "My workflow" } as Workflow} open
        onOpenChange={onOpenChange} onConfirm={onConfirm} isPending={false}
        title="Delete workflow" description="Delete" warning="Cannot be undone" pendingLabel="Deleting..." />)
    const input = screen.getByRole("textbox", { name: "To confirm, type My workflow" })
    const confirm = screen.getByRole("button", { name: "Delete workflow" }) as HTMLButtonElement
    await user.type(input, "wrong")
    expect(confirm.disabled).toBe(true)
    await user.click(confirm)
    expect(onConfirm).not.toHaveBeenCalled()
    expect(onOpenChange).not.toHaveBeenCalled()
    await user.clear(input)
    await user.type(input, "My workflow")
    await waitFor(() => expect(confirm.disabled).toBe(false))
    await user.click(confirm)
    await waitFor(() => expect(onConfirm).toHaveBeenCalledOnce())
    expect(onOpenChange).toHaveBeenCalledWith(false)
})

/** DOM methods Radix Select needs in jsdom. */
function installSelectStubs() {
    if (!Element.prototype.hasPointerCapture) {
        Element.prototype.hasPointerCapture = () => false
        Element.prototype.setPointerCapture = () => {}
        Element.prototype.releasePointerCapture = () => {}
    }
    if (!Element.prototype.scrollIntoView) Element.prototype.scrollIntoView = () => {}
    if (!window.matchMedia) {
        vi.stubGlobal("matchMedia", (query: string) => ({
            matches: false, media: query, onchange: null,
            addEventListener: () => {}, removeEventListener: () => {},
            addListener: () => {}, removeListener: () => {}, dispatchEvent: () => false,
        }))
    }
}

function ScheduleTouched() {
    const { touchedFields } = useFormState()
    return <output>{touchedFields.timezone ? "timezone touched" : "timezone untouched"}</output>
}

function ScheduleHarness({ cronExpression = "0 0 * * *", timezone = "UTC", runnable = true, previewActive = true } = {}) {
    const form = useForm({ defaultValues: { cronExpression, timezone } })
    return (
        <Form {...form}>
            <form>
                <WorkflowScheduleFields runnable={runnable} previewActive={previewActive} />
                <ScheduleTouched />
                <button type="button" onClick={() => form.setFocus("timezone")}>Focus timezone</button>
                <button type="button" onClick={() => form.reset({ cronExpression: "0 * * * *", timezone: "UTC" })}>
                    Reset schedule
                </button>
            </form>
        </Form>
    )
}

it("clears a chosen Custom preset when a preset expression is typed or the form resets", async () => {
    installSelectStubs()
    const user = userEvent.setup()
    render(<ScheduleHarness />)
    const preset = screen.getByRole("combobox", { name: "Schedule preset" })
    expect(preset.textContent).toContain("Daily")
    // The preset description is programmatically associated, not just nearby.
    const describedBy = preset.getAttribute("aria-describedby")
    expect(describedBy).toBeTruthy()
    expect(document.getElementById(describedBy!)?.textContent).toMatch(/How often to run/)
    const timezone = screen.getByRole("combobox", { name: "Timezone" })
    const timezoneDescribedBy = timezone.getAttribute("aria-describedby")?.split(" ") ?? []
    expect(timezoneDescribedBy.map((id) => document.getElementById(id)?.textContent).join(" "))
        .toMatch(/wall-clock time in this timezone/)

    await user.click(preset)
    await user.click(await screen.findByRole("option", { name: "Custom" }))
    expect(preset.textContent).toContain("Custom")

    // Typing a preset expression replaces the sticky Custom label.
    fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "0 * * * *" } })
    expect(preset.textContent).toContain("Hourly")
    const preview = screen.getByText(/Runs every hour/)
    expect(preview.getAttribute("aria-live")).toBeNull()

    // Choosing Custom again, then resetting the form, also clears it.
    await user.click(preset)
    await user.click(await screen.findByRole("option", { name: "Custom" }))
    expect(preset.textContent).toContain("Custom")
    await user.click(screen.getByRole("button", { name: "Reset schedule" }))
    expect(preset.textContent).toContain("Hourly")
})

it("wires the timezone select ref and blur into the form field", async () => {
    installSelectStubs()
    const user = userEvent.setup()
    render(<ScheduleHarness />)
    const timezone = screen.getByRole("combobox", { name: "Timezone" })

    await user.click(screen.getByRole("button", { name: "Focus timezone" }))
    expect(document.activeElement).toBe(timezone)
    expect(screen.getByText("timezone untouched")).toBeTruthy()

    await user.click(screen.getByLabelText("Cron expression"))
    expect(await screen.findByText("timezone touched")).toBeTruthy()
})

it("refreshes the next-run preview on the minute tick", () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date("2026-01-01T00:00:30Z"))
    render(<ScheduleHarness cronExpression="*/15 * * * *" />)
    expect(screen.getByText(/Next cron occurrence:/).textContent).toContain("00:15")

    act(() => {
        vi.advanceTimersByTime(15 * 60_000)
    })
    expect(screen.getByText(/Next cron occurrence:/).textContent).toContain("00:30")
})

it("warns advisedly, without blocking, when the preview shows no occurrence in the timezone", () => {
    installSelectStubs()
    // October 1 is a Sunday only in years when it is the first Sunday of
    // October, which is exactly when Australia/Sydney springs forward
    // 02:00 -> 03:00, so 02:30 that day never occurs in that zone and
    // the server rejects the combination. The preview must not claim it
    // runs or name a next occurrence, but also must not claim
    // definitively that it never runs: the preview's embedded timezone
    // data can differ from the server's, so the warning is advisory
    // and saving stays allowed for the server to decide.
    render(<ScheduleHarness cronExpression="30 2 */100 10 */7" timezone="Australia/Sydney" />)
    expect(screen.getByText(
        "The schedule preview shows no occurrence of this schedule in Australia/Sydney, so it may never run there. You can still save; the server confirms the schedule on save and rejects it if it never runs there.",
    )).toBeTruthy()
    expect(screen.queryByText(/This schedule never runs/)).toBeNull()
    expect(screen.queryByText(/Runs /)).toBeNull()
    expect(screen.queryByText(/Next cron occurrence:/)).toBeNull()
})

it("previews a calendar-impossible schedule as definitively never running", () => {
    installSelectStubs()
    // February 30 occurs on no calendar, in any timezone and whatever
    // the timezone data says, so this claim stays definitive (and the
    // schema blocks it on submit).
    render(<ScheduleHarness cronExpression="0 0 30 2 *" timezone="Australia/Sydney" />)
    expect(screen.getByText(
        "This schedule never runs in Australia/Sydney. Check the day-of-month, month and time fields",
    )).toBeTruthy()
    expect(screen.queryByText(/may never run/)).toBeNull()
    expect(screen.queryByText(/Runs /)).toBeNull()
    expect(screen.queryByText(/Next cron occurrence:/)).toBeNull()
})

it("previews only the configured schedule for a workflow that does not run", () => {
    installSelectStubs()
    // A terminated or not-yet-completed build in the update dialog: like
    // the card and details, the preview shows the configured schedule
    // without claiming it runs or naming a next occurrence.
    render(<ScheduleHarness runnable={false} />)
    expect(screen.getByText("Configured schedule: daily at 00:00 (UTC).")).toBeTruthy()
    expect(screen.queryByText(/Runs /)).toBeNull()
    expect(screen.queryByText(/Next cron occurrence:/)).toBeNull()
})

it("shows an empty timezone as UTC in the select and preview", () => {
    installSelectStubs()
    render(<ScheduleHarness timezone="" />)
    expect(screen.getByRole("combobox", { name: "Timezone" }).textContent).toContain("UTC")
    expect(screen.getByText(/Runs daily at 00:00 \(UTC\)\. Next cron occurrence:/).textContent)
        .toContain("Preview is advisory; the server confirms the schedule on save.")
})

it("previews a stored zone the browser Intl data cannot resolve", () => {
    installSelectStubs()
    // America/Coyhaique is in the catalog but a browser on older
    // timezone data cannot resolve it in Intl. The preview worker
    // resolves it from embedded timezone data, so the form previews
    // the next occurrence instead of reporting the preview
    // unavailable; only rendering that occurrence in local wall time
    // can fall back to the UTC instant.
    render(<ScheduleHarness timezone="America/Coyhaique" />)
    expect(screen.getByRole("combobox", { name: "Timezone" }).textContent)
        .toContain("America/Coyhaique")
    expect(screen.getByText(/Runs daily at 00:00 \(America\/Coyhaique\)\. Next cron occurrence:/))
        .toBeTruthy()
    expect(screen.queryByText(/server may reject/)).toBeNull()
    expect(screen.queryByText(/preview is unavailable/)).toBeNull()
})

it("shows a loading preview without claiming the schedule runs", () => {
    installSelectStubs()
    previewMock.mockReturnValue({ status: "loading" })
    render(<ScheduleHarness />)
    expect(screen.getByText(/Loading schedule preview\.\.\./)).toBeTruthy()
    expect(screen.queryByText(/Runs /)).toBeNull()
    expect(screen.queryByText(/Next cron occurrence:/)).toBeNull()
})

it("shows an advisory unavailable preview when the worker fails", () => {
    installSelectStubs()
    previewMock.mockReturnValue({
        status: "error", errorKind: "unavailable", message: "Schedule preview is unavailable",
    })
    render(<ScheduleHarness />)
    expect(screen.getByText(
        "The schedule preview is unavailable for UTC. You can still save; the server confirms the schedule on save.",
    )).toBeTruthy()
    expect(screen.queryByText(/Runs /)).toBeNull()
    expect(screen.queryByText(/Next cron occurrence:/)).toBeNull()
})

it("does not request a preview for a synchronously invalid schedule", () => {
    installSelectStubs()
    render(<ScheduleHarness cronExpression="60 * * * *" />)
    expect(previewMock).toHaveBeenCalledWith(null, "UTC", expect.any(Date))
    expect(screen.queryByText(/Loading schedule preview/)).toBeNull()
    expect(screen.queryByText(/Next cron occurrence:/)).toBeNull()
})

it("sends no preview request while the schedule step is inactive", () => {
    installSelectStubs()
    const { rerender } = render(<ScheduleHarness previewActive={false} />)
    // The hook is called with a null expression, so no worker or
    // WebAssembly bundle loads for a step the user has not reached.
    expect(previewMock).toHaveBeenCalled()
    expect(previewMock.mock.calls.every(([expression]) => expression === null)).toBe(true)
    previewMock.mockClear()
    rerender(<ScheduleHarness previewActive />)
    expect(previewMock.mock.calls.some(([expression]) => expression === "0 0 * * *")).toBe(true)
})
