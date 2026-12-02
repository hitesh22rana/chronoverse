import { apiEndpoints } from "./endpoints"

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
    const { signal, beforeDispatch, ...request } = options
    signal?.throwIfAborted()
    const headers = new Headers(options.headers)
    if (!headers.has("Content-Type")) {
        headers.set("Content-Type", "application/json")
    }
    const method = (options.method ?? "GET").toUpperCase()
    if (!headers.has("X-CSRF-Token") && method !== "GET" && method !== "HEAD" && typeof document !== "undefined") {
        const csrf = await resolveCsrfToken(signal)
        signal?.throwIfAborted()
        if (csrf) {
            headers.set("X-CSRF-Token", csrf)
        }
    }

    beforeDispatch?.()
    return fetch(url, {
        ...request,
        ...(signal === undefined ? {} : { signal }),
        ...(method === "GET" || method === "HEAD" ? { cache: "no-store" } : {}),
        credentials: "include",
        headers,
    })
}

export async function fetchApi(
    url: string,
    errorMessage = "API request failed",
    options: ApiRequestOptions = {},
) {
    const response = await fetchWithCredentials(url, options)
    if (!response.ok) {
        let detail = ""
        try {
            detail = (await response.text()).trim()
        } catch {
            // Unreadable body; fall back to the generic message.
        }
        throw Object.assign(new Error(detail ? `${errorMessage}: ${detail}` : errorMessage), { status: response.status })
    }

    return response
}

export async function fetchApiJson<T>(
    url: string,
    errorMessage = "API request failed",
    options: ApiRequestOptions = {},
) {
    const response = await fetchApi(url, errorMessage, options)
    return response.json() as Promise<T>
}

export function createIdempotencyKey() {
    if (typeof globalThis.crypto?.randomUUID !== "function") {
        throw new Error("secure idempotency key generation is unavailable")
    }

    return globalThis.crypto.randomUUID()
}
