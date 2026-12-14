import { describe, expect, it } from "vitest"

import { formatMilliseconds } from "./utils"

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
