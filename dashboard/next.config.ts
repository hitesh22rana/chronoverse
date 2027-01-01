import type { NextConfig } from "next";

// HSTS is ignored over plain HTTP (inert locally, active in prod).
// connect-src stays scheme-wide: the API origin is NEXT_PUBLIC_API_URL.
// script-src needs 'unsafe-inline': Next inlines bootstrap + __next_f flight
// data; strict nonces would need per-request middleware plumbing. It also
// needs 'wasm-unsafe-eval': the schedule preview worker compiles the
// wallcron WebAssembly bundle, which WebAssembly compilation counts as
// eval under CSP without this narrower allowance. Dev runtimes
// additionally eval for Fast Refresh and server-component stacks, so
// allow 'unsafe-eval' outside production only. worker-src 'self' covers
// the preview worker script itself; it loads only same-origin assets.
const scriptSrc = ["'self'", "'unsafe-inline'", "'wasm-unsafe-eval'"]
if (process.env.NODE_ENV !== "production") {
    scriptSrc.push("'unsafe-eval'")
}
const securityHeaders = [
    {
        key: "Strict-Transport-Security",
        value: "max-age=63072000; includeSubDomains",
    },
    {
        key: "X-Content-Type-Options",
        value: "nosniff",
    },
    {
        key: "X-Frame-Options",
        value: "DENY",
    },
    {
        key: "Referrer-Policy",
        value: "strict-origin-when-cross-origin",
    },
    {
        key: "Content-Security-Policy",
        value: [
            "default-src 'self'",
            `script-src ${scriptSrc.join(" ")}`,
            "style-src 'self' 'unsafe-inline'",
            "img-src 'self' data: https:",
            "font-src 'self' data:",
            "connect-src 'self' http: https:",
            "worker-src 'self'",
            "frame-ancestors 'none'",
            "base-uri 'self'",
            "form-action 'self'",
        ].join("; "),
    },
];

// The schedule preview bundle under /wasm/ is content-hashed
// (wallcron.<hash>.wasm, wasm_exec.<hash>.js), so those assets can
// be cached immutably: a new bundle is a new URL. The manifest that
// names them has a stable URL and must revalidate, or a cached
// manifest from an earlier deploy would name assets that no longer
// exist. The hashed rules match only the generated asset shapes, so
// the manifest never inherits the immutable policy.
const wasmCacheHeaders = [
    {
        source: "/wasm/manifest.json",
        headers: [{ key: "Cache-Control", value: "no-cache" }],
    },
    {
        source: "/wasm/:file(wallcron\\.[0-9a-f]{16}\\.wasm)",
        headers: [{
            key: "Cache-Control",
            value: "public, max-age=31536000, immutable",
        }],
    },
    {
        source: "/wasm/:file(wasm_exec\\.[0-9a-f]{16}\\.js)",
        headers: [{
            key: "Cache-Control",
            value: "public, max-age=31536000, immutable",
        }],
    },
];

const nextConfig: NextConfig = {
  reactCompiler: true,
  typescript: {
    ignoreBuildErrors: true,
  },
  output: 'standalone',
  async headers() {
    return [
      {
        source: "/:path*",
        headers: securityHeaders,
      },
      ...wasmCacheHeaders,
    ];
  },
};

export default nextConfig;
