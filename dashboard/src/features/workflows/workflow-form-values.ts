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
 * Whether two stored/submitted payloads carry the same JSON value,
 * regardless of object key order or whitespace: the server may store a
 * payload reserialized in a different key order than the form submits,
 * and that alone is not a configuration change. Array order still
 * matters. A payload that does not parse as JSON falls back to exact
 * string comparison, so unparseable contents only match themselves.
 */
export function workflowPayloadsEqual(left: string, right: string): boolean {
    if (left === right) return true
    let parsedLeft: unknown
    let parsedRight: unknown
    try {
        parsedLeft = JSON.parse(left)
        parsedRight = JSON.parse(right)
    } catch {
        return false
    }
    return jsonValuesEqual(parsedLeft, parsedRight)
}

function jsonValuesEqual(left: unknown, right: unknown): boolean {
    if (left === right) return true
    if (typeof left !== "object" || typeof right !== "object" || left === null || right === null) {
        return false
    }
    if (Array.isArray(left) || Array.isArray(right)) {
        return Array.isArray(left) && Array.isArray(right)
            && left.length === right.length
            && left.every((value, index) => jsonValuesEqual(value, right[index]))
    }
    // Own keys only, so "__proto__" and friends compare as the JSON
    // properties they are, not through the prototype chain.
    const leftKeys = Object.keys(left)
    const rightKeys = Object.keys(right)
    return leftKeys.length === rightKeys.length
        && leftKeys.every((key) => Object.hasOwn(right, key)
            && jsonValuesEqual(
                (left as Record<string, unknown>)[key],
                (right as Record<string, unknown>)[key],
            ))
}

export function touchedFieldNames(touched: Record<string, unknown>, prefix = ""): string[] {
    return Object.entries(touched).flatMap(([key, value]) => {
        const path = prefix ? `${prefix}.${key}` : key
        if (value === true) return [path]
        if (value && typeof value === "object") return touchedFieldNames(value as Record<string, unknown>, path)
        return []
    })
}
