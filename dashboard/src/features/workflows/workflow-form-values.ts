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
        // fromEntries defines own properties, so a "__proto__" header name
        // round-trips instead of being swallowed by the prototype setter
        // an assignment on a plain object would invoke.
        const headersObject = Object.fromEntries(
            headers.filter((header) => header.key).map((header) => [header.key, header.value]),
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

/**
 * Canonical JSON text for one JSON value, or null when the text is not
 * a single valid JSON value. Numbers keep their original lexical
 * token; strings are decoded and re-encoded, so escape spellings of
 * the same string canonicalize together; object keys are sorted.
 */
function canonicalJsonText(text: string): string | null {
    let index = 0

    function fail(): never {
        throw new Error("invalid JSON")
    }

    function skipWhitespace() {
        while (index < text.length && " \t\n\r".includes(text[index])) index++
    }

    function parseString(): string {
        // text[index] is the opening quote.
        index++
        let decoded = ""
        while (index < text.length) {
            const char = text[index]
            if (char === '"') {
                index++
                return decoded
            }
            if (char === "\\") {
                decoded += parseEscape()
                continue
            }
            if (char < " ") fail()
            decoded += char
            index++
        }
        return fail()
    }

    function parseEscape(): string {
        // text[index] is the backslash.
        const escaped = text[index + 1]
        const simple: Record<string, string> = {
            '"': '"',
            "\\": "\\",
            "/": "/",
            b: "\b",
            f: "\f",
            n: "\n",
            r: "\r",
            t: "\t",
        }
        if (escaped !== undefined && Object.hasOwn(simple, escaped)) {
            index += 2
            return simple[escaped]
        }
        if (escaped !== "u") return fail()
        const code = parseUnicodeEscape(index)
        index += 6
        if (code >= 0xd800 && code <= 0xdbff) {
            // A high surrogate is only valid paired with a low one.
            if (text[index] !== "\\" || text[index + 1] !== "u") return fail()
            const low = parseUnicodeEscape(index)
            if (low < 0xdc00 || low > 0xdfff) return fail()
            index += 6
            return String.fromCharCode(code, low)
        }
        if (code >= 0xdc00 && code <= 0xdfff) return fail()
        return String.fromCharCode(code)
    }

    function parseUnicodeEscape(backslashIndex: number): number {
        const hex = text.slice(backslashIndex + 2, backslashIndex + 6)
        if (!/^[0-9a-fA-F]{4}$/.test(hex)) return fail()
        return Number.parseInt(hex, 16)
    }

    function parseValue(depth: number): string {
        if (depth > maxJsonNestingDepth) fail()
        skipWhitespace()
        const char = text[index]
        if (char === "{") return parseObject(depth)
        if (char === "[") return parseArray(depth)
        if (char === '"') return JSON.stringify(parseString())
        for (const literal of ["true", "false", "null"]) {
            if (text.startsWith(literal, index)) {
                index += literal.length
                return literal
            }
        }
        jsonNumberPattern.lastIndex = index
        const number = jsonNumberPattern.exec(text)
        if (number === null) return fail()
        index += number[0].length
        // The token is kept verbatim: 1, 1.0 and 1e2 stay distinct.
        return number[0]
    }

    function parseObject(depth: number): string {
        index++
        const entries = new Map<string, string>()
        skipWhitespace()
        if (text[index] === "}") {
            index++
            return "{}"
        }
        for (;;) {
            skipWhitespace()
            if (text[index] !== '"') fail()
            const key = parseString()
            if (entries.has(key)) fail()
            skipWhitespace()
            if (text[index] !== ":") fail()
            index++
            entries.set(key, parseValue(depth + 1))
            skipWhitespace()
            if (text[index] === ",") {
                index++
                continue
            }
            if (text[index] === "}") {
                index++
                break
            }
            fail()
        }
        const sorted = [...entries].sort(([leftKey], [rightKey]) => (leftKey < rightKey ? -1 : 1))
        return `{${sorted.map(([key, value]) => `${JSON.stringify(key)}:${value}`).join(",")}}`
    }

    function parseArray(depth: number): string {
        index++
        const items: string[] = []
        skipWhitespace()
        if (text[index] === "]") {
            index++
            return "[]"
        }
        for (;;) {
            items.push(parseValue(depth + 1))
            skipWhitespace()
            if (text[index] === ",") {
                index++
                continue
            }
            if (text[index] === "]") {
                index++
                break
            }
            fail()
        }
        return `[${items.join(",")}]`
    }

    try {
        const canonical = parseValue(0)
        skipWhitespace()
        return index === text.length ? canonical : null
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
