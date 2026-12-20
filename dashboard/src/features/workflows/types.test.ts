import { describe, expect, it } from "vitest"
import { isWorkflowRunnable } from "./types"

describe("isWorkflowRunnable", () => {
    it("is true only for a completed, non-terminated workflow", () => {
        expect(isWorkflowRunnable({ build_status: "COMPLETED" })).toBe(true)
        expect(isWorkflowRunnable({ build_status: "COMPLETED", terminated_at: "" })).toBe(true)
        expect(isWorkflowRunnable({
            build_status: "COMPLETED",
            terminated_at: "2026-01-01T00:00:00Z",
        })).toBe(false)
        expect(isWorkflowRunnable({ build_status: "QUEUED" })).toBe(false)
        expect(isWorkflowRunnable({ build_status: "FAILED" })).toBe(false)
        expect(isWorkflowRunnable(null)).toBe(false)
        expect(isWorkflowRunnable(undefined)).toBe(false)
    })
})
