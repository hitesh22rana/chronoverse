import { describe, expect, it } from "vitest"

import { formatMilliseconds, formatSeconds } from "./utils"

describe("formatSeconds", () => {
    it("renders each unit combination", () => {
        expect(formatSeconds(0)).toBe("0s")
        expect(formatSeconds(45)).toBe("45s")
        expect(formatSeconds(60)).toBe("1m")
        expect(formatSeconds(125)).toBe("2m 5s")
        expect(formatSeconds(3600)).toBe("1h")
        expect(formatSeconds(3661)).toBe("1h 1m 1s")
    })

    it("treats invalid values as zero", () => {
        expect(formatSeconds(Number.NaN)).toBe("0s")
    })
})

describe("formatMilliseconds", () => {
    it("keeps sub-second durations in milliseconds instead of rounding them away", () => {
        expect(formatMilliseconds(0)).toBe("0s")
        expect(formatMilliseconds(612)).toBe("612ms")
        expect(formatMilliseconds(999)).toBe("999ms")
    })

    it("formats whole seconds and above with the shared seconds formatter", () => {
        expect(formatMilliseconds(999.6)).toBe("1s")
        expect(formatMilliseconds(1000)).toBe("1s")
        expect(formatMilliseconds(2450)).toBe("2s")
        expect(formatMilliseconds(3660000)).toBe("1h 1m")
    })

    it("treats invalid values as zero", () => {
        expect(formatMilliseconds(Number.NaN)).toBe("0s")
        expect(formatMilliseconds(-5)).toBe("0s")
    })
})
