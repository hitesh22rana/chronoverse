import { afterEach, expect, it, vi } from "vitest"

afterEach(() => {
    vi.unstubAllEnvs()
    vi.resetModules()
})

it.each(["production", "development", "test"] as const)("applies security headers to every route in %s", async (mode) => {
    vi.stubEnv("NODE_ENV", mode)
    vi.resetModules()
    const { default: config } = await import("./next.config")
    const rules = await config.headers!()
    expect(rules).toHaveLength(4)
    expect(rules[0].source).toBe("/:path*")
    const headers = Object.fromEntries(rules[0].headers.map(({ key, value }) => [key, value]))
    expect(headers["Strict-Transport-Security"]).toBe("max-age=63072000; includeSubDomains")
    expect(headers["X-Content-Type-Options"]).toBe("nosniff")
    expect(headers["X-Frame-Options"]).toBe("DENY")
    expect(headers["Referrer-Policy"]).toBe("strict-origin-when-cross-origin")
    const directives = headers["Content-Security-Policy"].split("; ")
    expect(directives).toContain("frame-ancestors 'none'")
    expect(directives).toContain("base-uri 'self'")
    expect(directives).toContain("form-action 'self'")
    expect(directives).toContain("connect-src 'self' http: https:")
    expect(directives).toContain("worker-src 'self'")
    expect(directives.find((directive) => directive.startsWith("script-src "))).toBe(
        mode === "production"
            ? "script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval'"
            : "script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval' 'unsafe-eval'",
    )
    expect(config.output).toBe("standalone")
    expect(config.reactCompiler).toBe(true)
})

it("caches hashed wasm assets immutably and revalidates the manifest", async () => {
    const { default: config } = await import("./next.config")
    const rules = await config.headers!()
    const cacheBySource = new Map(rules.map((rule) => [
        rule.source,
        Object.fromEntries(rule.headers.map(({ key, value }) => [key, value]))["Cache-Control"],
    ]))
    expect(cacheBySource.get("/wasm/manifest.json")).toBe("no-cache")
    expect(cacheBySource.get("/wasm/:file(wallcron\\.[0-9a-f]{16}\\.wasm)"))
        .toBe("public, max-age=31536000, immutable")
    expect(cacheBySource.get("/wasm/:file(wasm_exec\\.[0-9a-f]{16}\\.js)"))
        .toBe("public, max-age=31536000, immutable")
    // The catch-all security rule sets no cache policy, so it cannot
    // override the wasm rules for those paths.
    expect(cacheBySource.get("/:path*")).toBeUndefined()
})
