import { apiEndpoints } from "./endpoints"
import { accountCsrf, accountView, expireAccount, requireAccount } from "@/features/auth/account-coordination"

function getCookie(name: string) {
    return document.cookie
        .split("; ")
        .find((c) => c.startsWith(name + "="))
        ?.split("=")[1] ?? ""
}

async function resolveCsrfToken(signal: RequestInit["signal"]): Promise<string> {
    const fromCookie = getCookie("csrf")
    if (fromCookie) {
        return fromCookie
    }
    try {
        // Configured base keeps edge path prefixes (e.g. /api).
        const res = await fetch(apiEndpoints.auth.csrf, {
            cache: "no-store",
            credentials: "include",
            signal,
        })
        if (res.ok) {
            const data = (await res.json()) as { csrfToken?: string }
            return data.csrfToken ?? ""
        }
    } catch {
        // No token available; caller sends the request without it.
    }
    return ""
}

type ApiRequestOptions = RequestInit & { beforeDispatch?: () => void }

async function fetchWithCredentials(url: string, options: ApiRequestOptions = {}) {
    const account = accountView().account
    requireAccount(account)
    const { beforeDispatch, ...request } = options
    const { signal } = request
    signal?.throwIfAborted()
    const headers = new Headers(options.headers)
    if (!headers.has("Content-Type")) {
        headers.set("Content-Type", "application/json")
    }
    const method = (options.method ?? "GET").toUpperCase()
    if (!headers.has("X-CSRF-Token") && method !== "GET" && method !== "HEAD" && typeof document !== "undefined") {
        let csrf: string
        try {
            csrf = account ? await accountCsrf(account, signal) : await resolveCsrfToken(signal)
        } catch (error) {
            // The CSRF endpoint is protected too, so a rejection there must
            // retire the account like any other protected 401.
            if (account && (error as { status?: number }).status === 401) expireAccount(account)
            throw error
        }
        signal?.throwIfAborted()
        if (csrf) {
            headers.set("X-CSRF-Token", csrf)
        }
    }

    requireAccount(account)
    beforeDispatch?.()
    return fetch(url, {
        ...request,
        ...(method === "GET" || method === "HEAD" ? { cache: "no-store" } : {}),
        credentials: "include",
        ...(account && !signal ? { signal: account.signal } : {}),
        headers,
    })
}

export async function fetchApi(
    url: string,
    errorMessage = "API request failed",
    options: ApiRequestOptions = {},
) {
    const account = accountView().account
    const response = await fetchWithCredentials(url, options)
    if (response.status === 401) expireAccount(account)
    requireAccount(account)
    if (!response.ok) {
        let detail = ""
        try {
            detail = (await response.text()).trim()
        } catch {
            // Unreadable body; fall back to the generic message.
        }
        requireAccount(account)
        throw Object.assign(new Error(detail ? `${errorMessage}: ${detail}` : errorMessage), { status: response.status })
    }

    return response
}

export async function fetchApiJson<T>(
    url: string,
    errorMessage = "API request failed",
    options: ApiRequestOptions = {},
) {
    const account = accountView().account
    const response = await fetchApi(url, errorMessage, options)
    const result = await response.json() as T
    requireAccount(account)
    return result
}

export function createIdempotencyKey() {
    if (typeof globalThis.crypto?.randomUUID !== "function") {
        throw new Error("secure idempotency key generation is unavailable")
    }

    return globalThis.crypto.randomUUID()
}
