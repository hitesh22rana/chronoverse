import { expect, it, vi } from "vitest"
import LoginPage from "@/features/auth/login-page"
import Page from "./page"

vi.mock("@/features/auth/login-page", () => ({ default: () => null }))

it.each<[Record<string, string | string[] | undefined>, boolean]>([
    [{}, false],
    [{ reconnect: "1" }, true],
    [{ reconnect: ["1", "1"] }, false],
    [{ reconnect: "1", extra: "1" }, false],
])("only enters recovery for the exact reconnect query %j", async (params, reconnect) => {
    const element = await Page({ searchParams: Promise.resolve(params) })
    expect(element.type).toBe(LoginPage)
    expect(element.props).toEqual({ reconnect })
})
