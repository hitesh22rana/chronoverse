// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import * as coordinator from "./account-coordination"
import LoginPage from "./login-page"
import SignupPage from "./signup-page"

const mocks = vi.hoisted(() => ({ toastError: vi.fn(), login: vi.fn(), signup: vi.fn(), isLoginLoading: false, isSignupLoading: false }))
vi.mock("./use-auth", () => ({ useAuth: () => mocks }))
vi.mock("sonner", () => ({ toast: { error: mocks.toastError } }))

beforeEach(() => {
    vi.clearAllMocks()
    mocks.isLoginLoading = false
    mocks.isSignupLoading = false
})
afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
})

it("validates required login fields and submits only email and password", async () => {
    const user = userEvent.setup()
    render(<LoginPage />)
    await user.click(screen.getByRole("button", { name: "Sign in" }))
    expect(await screen.findByText("Password is required")).toBeTruthy()
    expect(screen.getByText("Please enter a valid email")).toBeTruthy()
    expect(mocks.login).not.toHaveBeenCalled()
    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "person@example.com" } })
    await waitFor(() => expect(screen.queryByText("Please enter a valid email")).toBeNull(), { timeout: 3000 })
    const password = screen.getByLabelText("Password")
    expect(password.getAttribute("type")).toBe("password")
    fireEvent.change(password, { target: { value: "Orchid!River!Lighthouse!9" } })
    await waitFor(() => expect((password as HTMLInputElement).value).toBe("Orchid!River!Lighthouse!9"), { timeout: 3000 })
    await user.click(screen.getByRole("button", { name: "Sign in" }))
    await waitFor(() => expect(mocks.login).toHaveBeenCalledExactlyOnceWith({ email: "person@example.com", password: "Orchid!River!Lighthouse!9" }), { timeout: 3000 })
    expect(screen.getByRole("link", { name: "Sign up" }).getAttribute("href")).toBe("/signup")
})

it("shows the pending label and disables the button while signing in", () => {
    mocks.isLoginLoading = true
    render(<LoginPage />)
    const button = screen.getByRole("button", { name: "Signing in..." }) as HTMLButtonElement
    expect(button.disabled).toBe(true)
})

it("validates signup confirmation and excludes it from the account command", async () => {
    const user = userEvent.setup()
    render(<SignupPage />)
    await user.click(screen.getByRole("button", { name: "Create account" }))
    expect(await screen.findByText("Please confirm your password")).toBeTruthy()
    expect(mocks.signup).not.toHaveBeenCalled()
    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "person@example.com" } })
    await waitFor(() => expect(screen.queryByText("Please enter a valid email")).toBeNull(), { timeout: 3000 })
    fireEvent.change(screen.getByLabelText("Password", { exact: true }), { target: { value: "Orchid!River!Lighthouse!9" } })
    const confirmation = screen.getByLabelText("Confirm Password")
    expect(confirmation.getAttribute("type")).toBe("password")
    fireEvent.change(confirmation, { target: { value: "different" } })
    await user.click(screen.getByRole("button", { name: "Create account" }))
    expect(await screen.findByText("Passwords do not match")).toBeTruthy()
    expect(mocks.signup).not.toHaveBeenCalled()
    await user.clear(confirmation)
    await waitFor(() => expect(screen.queryByText("Passwords do not match")).toBeNull(), { timeout: 3000 })
    fireEvent.change(confirmation, { target: { value: "Orchid!River!Lighthouse!9" } })
    await waitFor(() => expect((confirmation as HTMLInputElement).value).toBe("Orchid!River!Lighthouse!9"), { timeout: 3000 })
    await user.click(screen.getByRole("button", { name: "Create account" }))
    await waitFor(() => expect(mocks.signup).toHaveBeenCalledExactlyOnceWith({ email: "person@example.com", password: "Orchid!River!Lighthouse!9" }), { timeout: 3000 })
    expect(screen.getByRole("link", { name: "Sign in" }).getAttribute("href")).toBe("/login")
})

it("shows the pending label and disables the button while creating an account", () => {
    mocks.isSignupLoading = true
    render(<SignupPage />)
    const button = screen.getByRole("button", { name: "Creating account..." }) as HTMLButtonElement
    expect(button.disabled).toBe(true)
})


it.each([
    ["continue", true, false],
    ["locked", false, false],
    ["locked", true, true],
] as const)("offers sign-out retry only for an eligible locked account (%s, eligible=%s)", async (state, eligible, visible) => {
    vi.spyOn(coordinator, "accountView").mockReturnValue({ state, retryLogout: eligible })
    vi.spyOn(coordinator, "captureAccountIntent").mockReturnValue("account")
    const current = vi.spyOn(coordinator, "accountIntentIsCurrent").mockImplementation((token) => token === "retry")
    const retry = vi.spyOn(coordinator, "retryAccountLogout").mockImplementation(async (started) => {
        started?.("retry")
        throw new Error("Session store unavailable")
    })
    const user = userEvent.setup()
    render(<LoginPage reconnect />)

    expect(screen.getByText("Sign in again to verify your dashboard account.")).toBeTruthy()
    if (visible) {
        await user.click(screen.getByRole("button", { name: "Retry sign-out" }))
        expect(retry).toHaveBeenCalledTimes(1)
        expect(current).toHaveBeenCalledWith("retry")
        expect(mocks.toastError).toHaveBeenCalledWith("Could not confirm server sign-out. Reconnect to continue.")
    } else {
        expect(screen.queryByRole("button", { name: "Retry sign-out" })).toBeNull()
        expect(retry).not.toHaveBeenCalled()
    }
})

it.each(["unmount", "replace", "abort"])("silences retry errors after %s", async (reason) => {
    vi.spyOn(coordinator, "accountView").mockReturnValue({ state: "locked", retryLogout: true })
    vi.spyOn(coordinator, "captureAccountIntent").mockReturnValue("original")
    const current = vi.spyOn(coordinator, "accountIntentIsCurrent").mockReturnValue(true)
    const response = Promise.withResolvers<void>()
    vi.spyOn(coordinator, "retryAccountLogout").mockReturnValue(response.promise)
    const page = render(<LoginPage reconnect />)
    await userEvent.setup().click(screen.getByRole("button", { name: "Retry sign-out" }))
    if (reason === "unmount") page.unmount()
    else if (reason === "replace") current.mockReturnValue(false)
    await act(async () => response.reject(reason === "abort" ? new DOMException("Retired retry", "AbortError") : new Error("Retired retry")))
    expect(mocks.toastError).not.toHaveBeenCalled()
})

it("drops a retry click after browser storage becomes unreadable", async () => {
    vi.spyOn(coordinator, "accountView").mockReturnValue({ state: "locked", retryLogout: true })
    vi.spyOn(coordinator, "captureAccountIntent").mockImplementation(() => { throw new Error("Storage blocked") })
    const retry = vi.spyOn(coordinator, "retryAccountLogout")
    render(<LoginPage reconnect />)
    await userEvent.setup().click(screen.getByRole("button", { name: "Retry sign-out" }))
    expect(retry).not.toHaveBeenCalled()
})
