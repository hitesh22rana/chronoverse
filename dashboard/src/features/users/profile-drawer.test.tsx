// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, render, renderHook, screen, waitFor, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import { queryKeys } from "@/lib/api/query-keys"

import { notificationStore } from "@/features/notifications/notification-reconciliation"
import { useNotifications } from "@/features/notifications/use-notifications"
import * as coordinator from "@/features/auth/account-coordination"
import { useUsers } from "./use-users"
import { ProfileDrawer } from "./profile-drawer"
import type { User } from "./types"

const mocks = vi.hoisted(() => ({
    fetchApi: vi.fn(),
    fetchApiJson: vi.fn(),
    replace: vi.fn(),
    refresh: vi.fn(),
    toast: { success: vi.fn(), error: vi.fn() },
    // Account reads reflect writes so opt-out reaches the real query.
    preference: "ALL" as User["notification_preference"],
}))

vi.mock("@/lib/api/client", () => ({ fetchApi: mocks.fetchApi, fetchApiJson: mocks.fetchApiJson, createIdempotencyKey: () => "key" }))
vi.mock("next/navigation", () => ({ useRouter: () => ({ replace: mocks.replace, refresh: mocks.refresh }) }))
vi.mock("sonner", () => ({ toast: mocks.toast }))

const account: User = {
    email: "jane.doe@example.com",
    notification_preference: "ALL",
    created_at: "2024-01-01T00:00:00Z",
    updated_at: "2024-02-01T00:00:00Z",
}

const pointerMembers = ["hasPointerCapture", "setPointerCapture", "releasePointerCapture", "scrollIntoView"] as const
const originals = pointerMembers.map((name) => Object.getOwnPropertyDescriptor(Element.prototype, name))
const clients: QueryClient[] = []

// Routes carry a NEXT_PUBLIC_API_URL prefix, so match the path tail.
const isRoute = (suffix: string, url: unknown) => String(url).endsWith(suffix)
const readsOf = (suffix: string) => mocks.fetchApiJson.mock.calls.filter(([url]) => isRoute(suffix, url)).length
const writesTo = (suffix: string) => mocks.fetchApi.mock.calls.filter(([url]) => isRoute(suffix, url))

beforeEach(() => {
    vi.clearAllMocks()
    mocks.preference = "ALL"
    mocks.fetchApi.mockImplementation(async (url: string, _message: string, init?: RequestInit) => {
        if (isRoute("/users", url) && init?.method === "PUT") {
            mocks.preference = JSON.parse(String(init.body)).notification_preference
        }
        return { ok: true }
    })
    mocks.fetchApiJson.mockImplementation(async (url: string) => isRoute("/users", url) ? { ...account, notification_preference: mocks.preference } : { notifications: [], cursor: null })
    Element.prototype.hasPointerCapture = () => false
    Element.prototype.setPointerCapture = () => {}
    Element.prototype.releasePointerCapture = () => {}
    Element.prototype.scrollIntoView = () => {}
})

afterEach(() => {
    cleanup()
    vi.useRealTimers()
    vi.restoreAllMocks()
    clients.splice(0).forEach((client) => client.clear())
    pointerMembers.forEach((name, index) => {
        const original = originals[index]
        if (original) Object.defineProperty(Element.prototype, name, original)
        else Reflect.deleteProperty(Element.prototype, name)
    })
})

function NotificationObserver() {
    useNotifications()
    return null
}

function mount(open = true) {
    // gcTime 0 would collect unobserved entries before assertions run.
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 60_000 }, mutations: { retry: false } } })
    clients.push(queryClient)
    const onClose = vi.fn()
    const user = userEvent.setup()
    const view = render(<QueryClientProvider client={queryClient}><NotificationObserver /><ProfileDrawer open={open} onClose={onClose} /></QueryClientProvider>)
    return { ...view, user, onClose, queryClient }
}

async function changePreference(user: ReturnType<typeof userEvent.setup>, label = "Important only") {
    await user.click(await screen.findByRole("combobox"))
    await user.click(await screen.findByRole("option", { name: label }))
    return screen.findByRole("dialog", { name: "Confirm Changes" })
}

it("waits for the account and displays its email, initials and dates", async () => {
    vi.setSystemTime(new Date("2024-02-03T00:00:00Z"))
    let release!: (_user: User) => void
    mocks.fetchApiJson.mockImplementation((url: string) => isRoute("/users", url) ? new Promise<User>((resolve) => { release = resolve }) : Promise.resolve({ notifications: [], cursor: null }))
    mount()
    expect(screen.queryByText("Profile")).toBeNull()

    await act(async () => { release(account) })

    expect(await screen.findByText(account.email)).toBeTruthy()
    expect(screen.getByText("jane.doe")).toBeTruthy()
    expect(screen.getByText("JD")).toBeTruthy()
    expect(screen.getByText("Joined about 1 month ago")).toBeTruthy()
    expect(screen.getByText("Last updated 2 days ago")).toBeTruthy()
    expect(screen.getByRole("combobox").textContent).toBe("All notifications")
})

it("does not render profile controls while closed", async () => {
    const { queryClient } = mount(false)
    // Wait for the account itself: the drawer also renders nothing while it loads.
    await waitFor(() => expect(queryClient.getQueryData(queryKeys.user)).toBeDefined())
    expect(screen.queryByRole("combobox")).toBeNull()
})

it("shows no profile and reports an account load error", async () => {
    mocks.fetchApiJson.mockRejectedValue(new Error("account unavailable"))
    mount()
    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("account unavailable"))
    expect(screen.queryByText("Profile")).toBeNull()
})

it("closes the drawer without signing out", async () => {
    const { user, onClose } = mount()
    await screen.findByText(account.email)
    await user.click(screen.getByRole("button", { name: "Close" }))
    expect(onClose).toHaveBeenCalledWith(false)
    expect(mocks.fetchApi).not.toHaveBeenCalled()
})

it.each(["Cancel", "Escape"])("cancels a preference change without writing it via %s", async (dismiss) => {
    const { user } = mount()
    const dialog = await changePreference(user)
    if (dismiss === "Escape") await user.keyboard("{Escape}")
    else await user.click(within(dialog).getByRole("button", { name: "Cancel" }))
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Confirm Changes" })).toBeNull())
    expect(mocks.fetchApi).not.toHaveBeenCalled()
})

it("ignores reselecting the current preference after cancelling", async () => {
    const { user } = mount()
    const dialog = await changePreference(user)
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }))
    await user.click(screen.getByRole("combobox"))
    await user.click(await screen.findByRole("option", { name: "All notifications" }))
    expect(screen.queryByRole("dialog", { name: "Confirm Changes" })).toBeNull()
    expect(mocks.fetchApi).not.toHaveBeenCalled()
})

it.each([
    ["Important only", "ALERTS", false],
    ["No notifications", "NONE", true],
])("confirms %s and leaves notifications %s", async (label, preference, optedOut) => {
    const { user, queryClient } = mount()
    const dialog = await changePreference(user, label)
    const userReads = readsOf("/users")
    const notificationReads = readsOf("/notifications")
    await user.click(within(dialog).getByRole("button", { name: "Confirm" }))
    await waitFor(() => expect(writesTo("/users")).toHaveLength(1))
    expect(writesTo("/users")[0].slice(1)).toEqual([
        "failed to update user",
        expect.objectContaining({ method: "PUT", body: JSON.stringify({ notification_preference: preference }) }),
    ])
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Confirm Changes" })).toBeNull())
    expect(mocks.toast.success).toHaveBeenCalledWith("user updated successfully")
    // Confirmed changes refresh the account and notification list.
    await waitFor(() => {
        expect(readsOf("/users")).toBeGreaterThan(userReads)
        if (optedOut) expect(readsOf("/notifications")).toBe(notificationReads)
        else expect(readsOf("/notifications")).toBeGreaterThan(notificationReads)
    })
    // The updated account disables notifications after opting out.
    await waitFor(() => expect(queryClient.getQueryData<User>(queryKeys.user)?.notification_preference).toBe(preference))
    const notifications = queryClient.getQueryCache().findAll({ queryKey: queryKeys.notifications }).at(-1)
    expect(notifications?.isDisabled()).toBe(optedOut)
})

it("locks confirmation during an update and retries a rejected preference", async () => {
    let reject!: (_error: Error) => void
    mocks.fetchApi.mockImplementationOnce(() => new Promise((_resolve, rejectPromise) => { reject = rejectPromise }))
    const { user } = mount()
    const dialog = await changePreference(user)
    await user.click(within(dialog).getByRole("button", { name: "Confirm" }))
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Updating..." })).toHaveProperty("disabled", true))
    expect(within(dialog).getByRole("button", { name: "Cancel" })).toHaveProperty("disabled", true)
    await user.click(within(dialog).getByRole("button", { name: "Updating..." }))
    expect(mocks.fetchApi).toHaveBeenCalledTimes(1)
    await act(async () => { reject(new Error("update rejected")) })
    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("update rejected"))
    expect(screen.getByRole("dialog", { name: "Confirm Changes" })).toBeTruthy()
    await user.click(within(dialog).getByRole("button", { name: "Confirm" }))
    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(2))
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Confirm Changes" })).toBeNull())
})

it("signs out once, disables the pending button and clears private cached data", async () => {
    let release!: () => void
    mocks.fetchApi.mockImplementationOnce(() => new Promise<void>((resolve) => { release = resolve }))
    const { user, queryClient } = mount()
    queryClient.setQueryData(["private-workflows"], ["private-workflow"])
    await user.click(await screen.findByRole("button", { name: "Sign Out" }))
    await waitFor(() => expect(screen.getByRole("button", { name: "Signing out..." })).toHaveProperty("disabled", true))
    await user.click(screen.getByRole("button", { name: "Signing out..." }))
    expect(mocks.fetchApi).toHaveBeenCalledTimes(1)
    expect(writesTo("/auth/logout")[0].slice(1)).toEqual(["failed to logout", { method: "POST" }])
    // Still cached while pending; only clear() removes it below.
    expect(queryClient.getQueryData(["private-workflows"])).toEqual(["private-workflow"])
    await act(async () => { release() })
    await waitFor(() => expect(mocks.replace).toHaveBeenCalledWith("/login"))
    expect(mocks.refresh).toHaveBeenCalledOnce()
    expect(queryClient.getQueryData(["private-workflows"])).toBeUndefined()
})

it("reports sign-out failures and still redirects to login", async () => {
    mocks.fetchApi.mockRejectedValueOnce(new Error("logout rejected"))
    const { user, queryClient } = mount()
    await screen.findByText(account.email)
    const session = notificationStore(queryClient).snapshot().session
    await user.click(await screen.findByRole("button", { name: "Sign Out" }))
    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("logout rejected"))
    expect(mocks.replace).toHaveBeenCalledWith("/login")
    expect(mocks.refresh).toHaveBeenCalledOnce()
    expect(session.aborted).toBe(true)
})

it("discards an open preference confirmation when the account changes", async () => {
    const { user, queryClient } = mount()
    await changePreference(user)
    mocks.fetchApiJson.mockImplementation(async (url: string) => isRoute("/users", url)
        ? { ...account, email: "replacement@example.com" }
        : { notifications: [] })
    await act(async () => { await queryClient.refetchQueries({ queryKey: queryKeys.user }) })
    expect(await screen.findByText("replacement@example.com")).toBeTruthy()
    expect(screen.queryByRole("dialog", { name: "Confirm Changes" })).toBeNull()
    expect(writesTo("/users")).toHaveLength(0)
})

it("renders the replacement account before TanStack publishes its User response", async () => {
    const { queryClient } = mount()
    await screen.findByText(account.email)
    act(() => notificationStore(queryClient).observe({ ...account, email: "replacement@example.com" }))
    expect(queryClient.getQueryData(queryKeys.user)).toEqual(account)
    expect(await screen.findByText("replacement@example.com")).toBeTruthy()
    expect(screen.queryByText(account.email)).toBeNull()
})

it.each([false, true])("closes confirmation once User verifies a lost write (late: %s)", async (late) => {
    const { user, queryClient } = mount()
    const dialog = await changePreference(user)
    mocks.fetchApi.mockImplementationOnce(async (_url, _message, options) => {
        options.beforeDispatch()
        if (!late) mocks.preference = "ALERTS"
        throw new Error("response lost")
    })
    await user.click(within(dialog).getByRole("button", { name: "Confirm" }))
    if (late) {
        await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("response lost"))
        expect(screen.getByRole("dialog", { name: "Confirm Changes" })).toBeTruthy()
        mocks.preference = "ALERTS"
        await act(async () => { await queryClient.refetchQueries({ queryKey: queryKeys.user }) })
    }
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Confirm Changes" })).toBeNull())
    expect(screen.getByRole("combobox").textContent).toBe("Important only")
    if (!late) expect(mocks.toast.error).not.toHaveBeenCalled()
})

it.each([true, false])("offers Profile recovery after failed verification (write acknowledged: %s)", async (acknowledged) => {
    const { user } = mount()
    const dialog = await changePreference(user)
    if (!acknowledged) mocks.fetchApi.mockImplementationOnce(async (_url, _message, options) => {
        options.beforeDispatch()
        throw new Error("response lost")
    })
    mocks.fetchApiJson.mockRejectedValueOnce(new Error("verification unavailable"))
    await user.click(within(dialog).getByRole("button", { name: "Confirm" }))
    expect(await screen.findByText("Notification preferences could not be checked.")).toBeTruthy()
    expect(screen.queryByRole("dialog", { name: "Confirm Changes" })).toBeNull()
    expect(screen.queryByRole("combobox")).toBeNull()
    const retry = Promise.withResolvers<User>()
    mocks.fetchApiJson.mockReturnValueOnce(retry.promise)
    await user.click(screen.getByRole("button", { name: "Retry preference" }))
    expect(screen.queryByRole("combobox")).toBeNull()
    await act(async () => retry.resolve({ ...account, notification_preference: "ALERTS" }))
    expect((await screen.findByRole("combobox")).textContent).toBe("Important only")
})


it("skips a queued preference write if the account changes before dispatch", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    clients.push(client)
    const wrapper = ({ children }: { children: React.ReactNode }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
    )
    const { result } = renderHook(() => useUsers(), { wrapper })
    await waitFor(() => expect(result.current.user?.email).toBe(account.email))
    vi.spyOn(coordinator, "accountIsCurrent").mockReturnValueOnce(true).mockReturnValue(false)
    const onSuccess = vi.fn()

    await act(async () => result.current.updateUser({ notification_preference: "ALERTS" }, onSuccess))

    expect(client.getMutationCache().getAll().at(-1)?.state).toMatchObject({ status: "success", data: false })
    expect(writesTo("/users")).toHaveLength(0)
    expect(onSuccess).not.toHaveBeenCalled()
})
