import {
    installSchedulePreviewWorker,
    type SchedulePreviewWorkerScope,
} from "./schedule-preview-worker"

// The worker entrypoint the schedule preview client constructs. All
// behaviour lives in schedule-preview-worker.ts; this file only
// binds it to the worker global scope. The WebAssembly bundle loads
// lazily on the first preview request, off the main thread.
installSchedulePreviewWorker(self as unknown as SchedulePreviewWorkerScope)
