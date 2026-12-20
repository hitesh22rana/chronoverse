export type HeaderFormValue = {
    id?: string
    key: string
    value: string
}

export type WorkflowConfigurationValues = {
    heartbeatPayload?: {
        endpoint: string
        expectedStatusCode: number
        headers: HeaderFormValue[]
        timeout: string
    }
    containerPayload?: {
        image: string
        cmd: string[]
        cmdIds?: string[]
        env: string[]
        envIds?: string[]
        timeout: string
    }
}

export function serializeWorkflowPayload(kind: string, data: WorkflowConfigurationValues) {
    let payload: string = "{}"

    if (kind === "HEARTBEAT") {
        const { endpoint, expectedStatusCode, headers = [], timeout } = data.heartbeatPayload ?? {
            endpoint: "",
            expectedStatusCode: 200,
            headers: [],
            timeout: "",
        }
        // Group rows by name first: the API accepts a string or an array
        // of strings per header, and a stored array value is shown as one
        // row per value, so serializing a replacement must emit repeated
        // names back as an array instead of keeping only the last row.
        // fromEntries defines own properties, so a "__proto__" header name
        // round-trips instead of being swallowed by the prototype setter
        // an assignment on a plain object would invoke.
        const headerValues = new Map<string, string[]>()
        for (const header of headers) {
            if (!header.key) continue
            const values = headerValues.get(header.key)
            if (values) values.push(header.value)
            else headerValues.set(header.key, [header.value])
        }
        const headersObject = Object.fromEntries(
            [...headerValues].map(([key, values]) => [key, values.length === 1 ? values[0] : values]),
        )

        payload = JSON.stringify({
            endpoint,
            expected_status_code: expectedStatusCode,
            headers: headersObject,
            ...(timeout ? { timeout } : {})
        })
    } else if (kind === "CONTAINER") {
        const { image, cmd = [], env = [], timeout } = data.containerPayload ?? {
            image: "",
            cmd: [],
            env: [],
            timeout: "",
        }
        // fromEntries, as for headers above: "__proto__=value" is a
        // variable like any other and must not be silently dropped.
        const envObject = Object.fromEntries(env.flatMap((item) => {
            const idx = item.indexOf("=")
            if (idx > 0) return [[item.slice(0, idx), item.slice(idx + 1)]]
            if (idx < 0 && item) return [[item, ""]]
            return []
        }))

        payload = JSON.stringify({
            image,
            ...(cmd && cmd.length > 0 ? { cmd } : {}),
            ...(env && env.length > 0 ? { env: envObject } : {}),
            ...(timeout ? { timeout } : {})
        })
    }
    return payload
}

/**
 * Whether two stored/submitted payloads carry the same canonical JSON
 * text: object key order, whitespace and string escapes are normalized
 * away (the server may store a payload reserialized in a different key
 * order than the form submits, and that alone is not a configuration
 * change), while array order still matters and numeric tokens are
 * preserved verbatim, so 1, 1.0 and 1e2 are distinct values exactly as
 * in the server's canonical payload comparison. A payload that is not
 * valid canonicalizable JSON (including duplicate object keys or
 * unpaired surrogate escapes, which the server rejects) falls back to
 * exact string comparison, so it only matches itself.
 */
export function workflowPayloadsEqual(left: string, right: string): boolean {
    if (left === right) return true
    const canonicalLeft = canonicalJsonText(left)
    return canonicalLeft !== null && canonicalLeft === canonicalJsonText(right)
}

// Mirrors the server canonicalizer's nesting bound, far beyond any
// legitimate workflow payload shape.
const maxJsonNestingDepth = 100

const jsonNumberPattern = /-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?/y

const simpleJsonEscapes: Record<string, string> = {
    '"': '"',
    "\\": "\\",
    "/": "/",
    b: "\b",
    f: "\f",
    n: "\n",
    r: "\r",
    t: "\t",
}

// Parser state threaded through the top-level helpers below: the text
// being canonicalized and the offset of the next unconsumed character.
type JsonParserState = {
    text: string
    index: number
}

function failJsonParse(): never {
    throw new Error("invalid JSON")
}

function skipJsonWhitespace(state: JsonParserState) {
    while (state.index < state.text.length && " \t\n\r".includes(state.text[state.index])) state.index++
}

function parseJsonUnicodeEscape(state: JsonParserState, backslashIndex: number): number {
    const hex = state.text.slice(backslashIndex + 2, backslashIndex + 6)
    if (!/^[0-9a-fA-F]{4}$/.test(hex)) return failJsonParse()
    return Number.parseInt(hex, 16)
}

function parseJsonEscape(state: JsonParserState): string {
    // state.text[state.index] is the backslash.
    const escaped = state.text[state.index + 1]
    if (escaped !== undefined && Object.hasOwn(simpleJsonEscapes, escaped)) {
        state.index += 2
        return simpleJsonEscapes[escaped]
    }
    if (escaped !== "u") return failJsonParse()
    const code = parseJsonUnicodeEscape(state, state.index)
    state.index += 6
    if (code >= 0xd800 && code <= 0xdbff) {
        // A high surrogate is only valid paired with a low one.
        if (state.text[state.index] !== "\\" || state.text[state.index + 1] !== "u") return failJsonParse()
        const low = parseJsonUnicodeEscape(state, state.index)
        if (low < 0xdc00 || low > 0xdfff) return failJsonParse()
        state.index += 6
        return String.fromCharCode(code, low)
    }
    if (code >= 0xdc00 && code <= 0xdfff) return failJsonParse()
    return String.fromCharCode(code)
}

function parseJsonString(state: JsonParserState): string {
    // state.text[state.index] is the opening quote.
    state.index++
    let decoded = ""
    while (state.index < state.text.length) {
        const char = state.text[state.index]
        if (char === '"') {
            state.index++
            return decoded
        }
        if (char === "\\") {
            decoded += parseJsonEscape(state)
            continue
        }
        if (char < " ") failJsonParse()
        decoded += char
        state.index++
    }
    return failJsonParse()
}

function parseJsonValue(state: JsonParserState, depth: number): string {
    if (depth > maxJsonNestingDepth) failJsonParse()
    skipJsonWhitespace(state)
    const char = state.text[state.index]
    if (char === "{") return parseJsonObject(state, depth)
    if (char === "[") return parseJsonArray(state, depth)
    if (char === '"') return JSON.stringify(parseJsonString(state))
    for (const literal of ["true", "false", "null"]) {
        if (state.text.startsWith(literal, state.index)) {
            state.index += literal.length
            return literal
        }
    }
    jsonNumberPattern.lastIndex = state.index
    const number = jsonNumberPattern.exec(state.text)
    if (number === null) return failJsonParse()
    state.index += number[0].length
    // The token is kept verbatim: 1, 1.0 and 1e2 stay distinct.
    return number[0]
}

function compareJsonObjectEntries([leftKey]: [string, string], [rightKey]: [string, string]): number {
    return leftKey < rightKey ? -1 : 1
}

function formatJsonObjectEntry([key, value]: [string, string]): string {
    return `${JSON.stringify(key)}:${value}`
}

function parseJsonObject(state: JsonParserState, depth: number): string {
    state.index++
    const entries = new Map<string, string>()
    skipJsonWhitespace(state)
    if (state.text[state.index] === "}") {
        state.index++
        return "{}"
    }
    for (;;) {
        skipJsonWhitespace(state)
        if (state.text[state.index] !== '"') failJsonParse()
        const key = parseJsonString(state)
        if (entries.has(key)) failJsonParse()
        skipJsonWhitespace(state)
        if (state.text[state.index] !== ":") failJsonParse()
        state.index++
        entries.set(key, parseJsonValue(state, depth + 1))
        skipJsonWhitespace(state)
        if (state.text[state.index] === ",") {
            state.index++
            continue
        }
        if (state.text[state.index] === "}") {
            state.index++
            break
        }
        failJsonParse()
    }
    const sorted = [...entries].sort(compareJsonObjectEntries)
    return `{${sorted.map(formatJsonObjectEntry).join(",")}}`
}

function parseJsonArray(state: JsonParserState, depth: number): string {
    state.index++
    const items: string[] = []
    skipJsonWhitespace(state)
    if (state.text[state.index] === "]") {
        state.index++
        return "[]"
    }
    for (;;) {
        items.push(parseJsonValue(state, depth + 1))
        skipJsonWhitespace(state)
        if (state.text[state.index] === ",") {
            state.index++
            continue
        }
        if (state.text[state.index] === "]") {
            state.index++
            break
        }
        failJsonParse()
    }
    return `[${items.join(",")}]`
}

/**
 * Canonical JSON text for one JSON value, or null when the text is not
 * a single valid JSON value. Numbers keep their original lexical
 * token; strings are decoded and re-encoded, so escape spellings of
 * the same string canonicalize together; object keys are sorted.
 */
function canonicalJsonText(text: string): string | null {
    const state: JsonParserState = { text, index: 0 }
    try {
        const canonical = parseJsonValue(state, 0)
        skipJsonWhitespace(state)
        return state.index === state.text.length ? canonical : null
    } catch {
        return null
    }
}

export function touchedFieldNames(touched: Record<string, unknown>, prefix = ""): string[] {
    return Object.entries(touched).flatMap(([key, value]) => {
        const path = prefix ? `${prefix}.${key}` : key
        if (value === true) return [path]
        if (value && typeof value === "object") return touchedFieldNames(value as Record<string, unknown>, path)
        return []
    })
}
