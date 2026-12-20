import { describe, expect, it } from "vitest"
import { touchedFieldNames, serializeWorkflowPayload, workflowPayloadsEqual, type WorkflowConfigurationValues } from "./workflow-form-values"

describe("serializeWorkflowPayload", () => {
    it("turns the heartbeat headers into an object and keeps a filled timeout", () => {
        const payload = serializeWorkflowPayload("HEARTBEAT", {
            heartbeatPayload: {
                endpoint: "https://example.com/health",
                expectedStatusCode: 204,
                headers: [
                    { id: "1", key: "X-Token", value: "secret" },
                    { id: "2", key: "Accept", value: "application/json" },
                ],
                timeout: "10s",
            },
        })

        expect(JSON.parse(payload)).toEqual({
            endpoint: "https://example.com/health",
            expected_status_code: 204,
            headers: { "X-Token": "secret", Accept: "application/json" },
            timeout: "10s",
        })
    })

    it("leaves a header row out when its name was never filled in", () => {
        // The header list starts with an unnamed row as soon as one is added.
        const payload = serializeWorkflowPayload("HEARTBEAT", {
            heartbeatPayload: {
                endpoint: "https://example.com/health",
                expectedStatusCode: 200,
                headers: [
                    { id: "1", key: "", value: "orphan value" },
                    { id: "2", key: "X-Token", value: "secret" },
                ],
                timeout: "",
            },
        })

        expect(JSON.parse(payload)).toEqual({
            endpoint: "https://example.com/health",
            expected_status_code: 200,
            headers: { "X-Token": "secret" },
        })
    })

    it("serializes repeated header names as an array of values", () => {
        // A stored array header value expands to one row per value;
        // serializing must group the rows back instead of keeping
        // only the last one, while single rows stay plain strings.
        const payload = serializeWorkflowPayload("HEARTBEAT", {
            heartbeatPayload: {
                endpoint: "https://example.com/health",
                expectedStatusCode: 200,
                headers: [
                    { id: "1", key: "Accept", value: "application/json" },
                    { id: "2", key: "X-Token", value: "secret" },
                    { id: "3", key: "Accept", value: "text/plain" },
                ],
                timeout: "",
            },
        })

        expect(JSON.parse(payload).headers).toEqual({
            Accept: ["application/json", "text/plain"],
            "X-Token": "secret",
        })
    })

    it("falls back to an empty heartbeat request when the form has no payload", () => {
        // The update form only fills the payload that matches the workflow kind.
        expect(serializeWorkflowPayload("HEARTBEAT", {})).toBe(
            JSON.stringify({ endpoint: "", expected_status_code: 200, headers: {} }),
        )
    })

    it("omits the container command, variables and timeout when none were set", () => {
        const payload = serializeWorkflowPayload("CONTAINER", {
            containerPayload: { image: "alpine:latest", cmd: [], env: [], timeout: "" },
        })

        expect(JSON.parse(payload)).toEqual({ image: "alpine:latest" })
    })

    it("keeps a container command and splits its variables on the first equals sign", () => {
        const payload = serializeWorkflowPayload("CONTAINER", {
            containerPayload: {
                image: "alpine:latest",
                cmd: ["sh", "-c", "echo hello"],
                env: ["MODE=prod", "TOKEN=abc=def"],
                timeout: "30s",
            },
        })

        expect(JSON.parse(payload)).toEqual({
            image: "alpine:latest",
            cmd: ["sh", "-c", "echo hello"],
            env: { MODE: "prod", TOKEN: "abc=def" },
            timeout: "30s",
        })
    })

    it("skips an untouched variable row and one whose name is empty", () => {
        // Adding a variable row appends an empty entry; a leading "=" is no name either.
        const payload = serializeWorkflowPayload("CONTAINER", {
            containerPayload: { image: "alpine:latest", cmd: [], env: ["", "=orphan"], timeout: "" },
        })

        // Rows that name nothing drop out, so an added-but-unused list sends no variables.
        expect(JSON.parse(payload)).toEqual({ image: "alpine:latest", env: {} })
    })

    it("falls back to an empty container command when the form has no payload", () => {
        expect(serializeWorkflowPayload("CONTAINER", {})).toBe(JSON.stringify({ image: "" }))
    })

    it("sends an empty object for a workflow kind it does not build a payload for", () => {
        // A workflow's kind is whatever the API reports, so an unknown one still saves.
        const values: WorkflowConfigurationValues = {}

        expect(serializeWorkflowPayload("SCHEDULED", values)).toBe("{}")
    })
})

it("round-trips __proto__ header and env names through serialize and parse", () => {
    // "__proto__" assigned on a plain object invokes the prototype
    // setter and silently drops the entry; it must serialize as an own
    // property and parse back as one, like constructor/toString.
    const heartbeat = JSON.parse(serializeWorkflowPayload("HEARTBEAT", {
        heartbeatPayload: {
            endpoint: "https://example.com/health",
            expectedStatusCode: 200,
            headers: [
                { key: "__proto__", value: "header-value" },
                { key: "constructor", value: "ctor-value" },
                { key: "toString", value: "string-value" },
            ],
            timeout: "",
        },
    }))
    expect(Object.hasOwn(heartbeat.headers, "__proto__")).toBe(true)
    expect(Object.entries(heartbeat.headers)).toEqual([
        ["__proto__", "header-value"],
        ["constructor", "ctor-value"],
        ["toString", "string-value"],
    ])

    const container = JSON.parse(serializeWorkflowPayload("CONTAINER", {
        containerPayload: {
            image: "alpine",
            cmd: [],
            env: ["__proto__=env-value", "constructor=ctor-value", "toString=string-value"],
            timeout: "",
        },
    }))
    expect(Object.hasOwn(container.env, "__proto__")).toBe(true)
    expect(Object.entries(container.env)).toEqual([
        ["__proto__", "env-value"],
        ["constructor", "ctor-value"],
        ["toString", "string-value"],
    ])
    // Serializing again from the parsed entries keeps every name.
    const reserialized = JSON.parse(serializeWorkflowPayload("CONTAINER", {
        containerPayload: {
            image: "alpine",
            cmd: [],
            env: Object.entries(container.env).map(([key, value]) => `${key}=${value}`),
            timeout: "",
        },
    }))
    expect(Object.entries(reserialized.env)).toEqual(Object.entries(container.env))
})

it("parses container env entries without dropping bare names or values", () => {
    const payload = JSON.parse(serializeWorkflowPayload("CONTAINER", {
        containerPayload: {
            image: "alpine",
            cmd: [],
            env: ["FOO=bar=baz", "BAZ", "EMPTY="],
            timeout: "",
        },
    }))
    expect(payload.env).toEqual({ FOO: "bar=baz", BAZ: "", EMPTY: "" })
})

it("compares payloads as canonical JSON text, ignoring object key order", () => {
    // A container payload the server stored reserialized in another
    // key order, nested env included, is the same configuration.
    expect(workflowPayloadsEqual(
        JSON.stringify({ image: "alpine:latest", cmd: ["sh", "-c", "echo hi"], env: { MODE: "prod", DEBUG: "1" }, timeout: "30s" }),
        '{"timeout":"30s","env":{"DEBUG":"1","MODE":"prod"},"cmd":["sh","-c","echo hi"],"image":"alpine:latest"}',
    )).toBe(true)
    // Numeric tokens are preserved verbatim, as in the server's
    // canonical comparison: respelling a number is a configuration
    // change even when the numeric value is the same, and integers
    // beyond float precision stay distinct.
    expect(workflowPayloadsEqual('{"a":1}', '{ "a" : 1 }')).toBe(true)
    expect(workflowPayloadsEqual('{"a":1}', '{ "a" : 1.0 }')).toBe(false)
    expect(workflowPayloadsEqual('{"a":100}', '{"a":1e2}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":0}', '{"a":-0}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":9007199254740993}', '{"a":9007199254740992}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":[1.0,2]}', '{"a":[1.0,2]}')).toBe(true)
    // String escape spellings of the same string canonicalize together.
    expect(workflowPayloadsEqual('{"a":"\\u0041\\n"}', '{"a":"A\\n"}')).toBe(true)
    // Array order, values and key sets still matter.
    expect(workflowPayloadsEqual('{"cmd":["sh","-c"]}', '{"cmd":["-c","sh"]}')).toBe(false)
    expect(workflowPayloadsEqual('{"image":"alpine"}', '{"image":"ubuntu"}')).toBe(false)
    expect(workflowPayloadsEqual('{"image":"alpine"}', '{"image":"alpine","timeout":"30s"}')).toBe(false)
    expect(workflowPayloadsEqual('{"cmd":["sh"]}', '{"cmd":{"0":"sh"}}')).toBe(false)
    expect(workflowPayloadsEqual('{"timeout":null}', '{"timeout":"30s"}')).toBe(false)
    expect(workflowPayloadsEqual('{"timeout":30}', '{"timeout":"30"}')).toBe(false)
    expect(workflowPayloadsEqual('{"env":{"__proto__":"x"}}', '{"env":{}}')).toBe(false)
    expect(workflowPayloadsEqual('{"env":{"__proto__":"x","MODE":"prod"}}', '{"env":{"MODE":"prod","__proto__":"x"}}')).toBe(true)
    // Unparseable payloads only match themselves, exactly. Duplicate
    // keys and unpaired surrogate escapes are rejected by the server
    // canonicalizer, so they take the same exact-match fallback.
    expect(workflowPayloadsEqual('{"a":1,"a":2}', '{"a":2}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"\\ud800"}', '{"a":"\\ufffd"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":01}', '{"a":1}')).toBe(false)
    expect(workflowPayloadsEqual("not json", "not json")).toBe(true)
    expect(workflowPayloadsEqual("not json", "also not json")).toBe(false)
    expect(workflowPayloadsEqual("not json", '{"image":"alpine"}')).toBe(false)
    expect(workflowPayloadsEqual("", "{}")).toBe(false)
    expect(workflowPayloadsEqual('{"a":1} {"b":2}', '{"a":1}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"\\x"}', '{"a":"x"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":tru}', '{"a":true}')).toBe(false)
    // Empty containers, literals and a paired surrogate escape
    // canonicalize like their literal spellings.
    expect(workflowPayloadsEqual('{"a":[],"b":{},"c":true,"d":false,"e":null}', '{"e":null,"d":false,"c":true,"b":{},"a":[]}')).toBe(true)
    expect(workflowPayloadsEqual('{"a":"\\ud83d\\ude00"}', '{"a":"😀"}')).toBe(true)
    // Nesting beyond the server canonicalizer's bound is not
    // canonicalizable, so a respelling of it does not match.
    const deep = `${"[".repeat(101)}1${"]".repeat(101)}`
    expect(workflowPayloadsEqual(deep, ` ${deep} `)).toBe(false)
    expect(workflowPayloadsEqual(deep, deep)).toBe(true)
})

it("rejects malformed JSON payloads instead of canonicalizing them", () => {
    // Each malformed payload is compared with the valid payload it
    // would canonicalize to if the defect were tolerated, so a parser
    // that accepted it would wrongly report the pair as equal. A
    // malformed payload therefore only ever matches itself exactly.
    // Control characters must be escaped inside a string: a literal
    // newline or tab is not the escaped spelling of the same string.
    expect(workflowPayloadsEqual('{"a":"x\ny"}', '{"a":"x\\ny"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"x\ty"}', '{"a":"x\\ty"}')).toBe(false)
    // Unterminated strings, including one ending in a lone backslash.
    expect(workflowPayloadsEqual('"abc', '"abc"')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"x}', '{"a":"x}"}')).toBe(false)
    expect(workflowPayloadsEqual('"\\', '""')).toBe(false)
    // Invalid \u escapes: non-hex digits and too few digits.
    expect(workflowPayloadsEqual('{"a":"\\u00g1"}', '{"a":"A"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"\\u041"}', '{"a":"A"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"\\u"}', '{"a":""}')).toBe(false)
    // Unpaired surrogates: a lone low surrogate, and a high surrogate
    // followed by a non-low escape (below the low range, above it, a
    // simple escape, or nothing at all).
    expect(workflowPayloadsEqual('{"a":"\\udc00"}', '{"a":"\\ufffd"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"\\udfff"}', '{"a":"\\ufffd"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"\\ud800\\u0041"}', '{"a":"A"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"\\ud800\\ue000"}', '{"a":"\\ue000"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"\\ud800\\n"}', '{"a":"\\n"}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":"\\ud800', '{"a":""}')).toBe(false)
    // Object keys must be strings and be followed by a colon.
    expect(workflowPayloadsEqual('{1:2}', '{"1":2}')).toBe(false)
    expect(workflowPayloadsEqual('{true:1}', '{"true":1}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":1,}', '{"a":1}')).toBe(false)
    expect(workflowPayloadsEqual('{', '{}')).toBe(false)
    expect(workflowPayloadsEqual('{"a" 1}', '{"a":1}')).toBe(false)
    expect(workflowPayloadsEqual('{"a"}', '{"a":null}')).toBe(false)
    expect(workflowPayloadsEqual('{"a"', '{"a":null}')).toBe(false)
    // Duplicate keys are duplicates after escape decoding too.
    expect(workflowPayloadsEqual('{"a":1,"\\u0061":2}', '{"a":2}')).toBe(false)
    // Arrays need commas between items and a closing bracket.
    expect(workflowPayloadsEqual('[1 2]', '[1,2]')).toBe(false)
    expect(workflowPayloadsEqual('[1', '[1]')).toBe(false)
    expect(workflowPayloadsEqual('[1,]', '[1]')).toBe(false)
    expect(workflowPayloadsEqual('[,1]', '[1]')).toBe(false)
    expect(workflowPayloadsEqual('[', '[]')).toBe(false)
    // Objects likewise need commas and a closing brace, and a value.
    expect(workflowPayloadsEqual('{"a":1 "b":2}', '{"a":1,"b":2}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":1', '{"a":1}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":}', '{"a":null}')).toBe(false)
    // Numbers and literals must be whole valid tokens.
    expect(workflowPayloadsEqual('{"a":1.}', '{"a":1}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":.5}', '{"a":0.5}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":+1}', '{"a":1}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":-}', '{"a":0}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":1e}', '{"a":1}')).toBe(false)
    expect(workflowPayloadsEqual('truex', 'true')).toBe(false)
    expect(workflowPayloadsEqual('   ', '')).toBe(false)
    // A malformed payload still matches itself exactly.
    expect(workflowPayloadsEqual('[1 2]', '[1 2]')).toBe(true)
})

it("canonicalizes every string escape and nesting at the depth bound", () => {
    // Every simple escape decodes to the same character as the
    // spelling JSON.stringify produces for it.
    expect(workflowPayloadsEqual(
        '{"a":"\\"\\\\\\/\\b\\f\\n\\r\\t"}',
        JSON.stringify({ a: '"\\/\b\f\n\r\t' }),
    )).toBe(true)
    // \u escapes at the surrogate range boundaries: the last BMP code
    // point below the high surrogates, the first above the low
    // surrogates, and the extreme surrogate pairs.
    expect(workflowPayloadsEqual('{"a":"\\ud7ff"}', '{"a":"\ud7ff"}')).toBe(true)
    expect(workflowPayloadsEqual('{"a":"\\ue000"}', '{"a":"\ue000"}')).toBe(true)
    expect(workflowPayloadsEqual('{"a":"\\ud800\\udc00"}', JSON.stringify({ a: "\u{10000}" }))).toBe(true)
    expect(workflowPayloadsEqual('{"a":"\\udbff\\udfff"}', JSON.stringify({ a: "\u{10ffff}" }))).toBe(true)
    // All four JSON whitespace characters are insignificant between tokens.
    expect(workflowPayloadsEqual('\t\r\n { "a" : [ 1 , 2 ] } \t', '{"a":[1,2]}')).toBe(true)
    // Numeric tokens stay verbatim, sign, fraction and exponent
    // spelling included.
    expect(workflowPayloadsEqual('{"a":-1.5e+10}', '{ "a" : -1.5e+10 }')).toBe(true)
    expect(workflowPayloadsEqual('{"a":-1.5e+10}', '{"a":-1.5E+10}')).toBe(false)
    expect(workflowPayloadsEqual('{"a":1e-10}', '{"a":1e-9}')).toBe(false)
    expect(workflowPayloadsEqual('{ "": "" }', '{"":""}')).toBe(true)
    // Nesting exactly at the bound canonicalizes, for arrays and
    // objects alike; one level deeper does not.
    const arrayAtBound = `${"[".repeat(100)}1${"]".repeat(100)}`
    expect(workflowPayloadsEqual(arrayAtBound, ` ${arrayAtBound} `)).toBe(true)
    const objectAtBound = `${'{"a":'.repeat(100)}1${"}".repeat(100)}`
    expect(workflowPayloadsEqual(objectAtBound, ` ${objectAtBound} `)).toBe(true)
    const objectBeyondBound = `${'{"a":'.repeat(101)}1${"}".repeat(101)}`
    expect(workflowPayloadsEqual(objectBeyondBound, ` ${objectBeyondBound} `)).toBe(false)
})

it("revalidates only touched leaves, including nested array fields", () => {
    expect(touchedFieldNames({
        name: true,
        untouched: false,
        absent: undefined,
        heartbeatPayload: { endpoint: true, headers: [{ key: false, value: true }] },
        containerPayload: {},
    })).toEqual(["name", "heartbeatPayload.endpoint", "heartbeatPayload.headers.0.value"])
})
