"use client"

import { WorkflowNumberField, WorkflowScheduleFields } from "./workflow-form-fields"

import { useEffect, useMemo, useRef, useState, type Dispatch, type SetStateAction } from "react"
import { zodResolver } from "@hookform/resolvers/zod"
import { useForm, useFormState, type Resolver, type UseFormReturn } from "react-hook-form"
import { updateWorkflowSchemaFor } from "./workflow-schemas"
import {
    Clock3,
    Settings2,
    Loader2,
} from "lucide-react"

import {
    Dialog,
    DialogContent,
    DialogDescription,
    DialogFooter,
    DialogHeader,
    DialogTitle
} from "@/components/ui/dialog"
import {
    Form,
    FormControl,
    FormField,
    FormItem,
    FormLabel,
    FormMessage
} from "@/components/ui/form"
import { Tabs, TabsList, TabsTrigger, TabsContent } from "@/components/ui/tabs"
import { Separator } from "@/components/ui/separator"
import { Input } from "@/components/ui/input"
import { Button } from "@/components/ui/button"
import { WorkflowConfigurationFields } from "./workflow-configuration-fields"
import { serializeWorkflowPayload, workflowPayloadsEqual, type WorkflowConfigurationValues } from "./workflow-form-values"
import { isWorkflowDetailsReady } from "./workflow-query-state"

import { toast } from "sonner"

import { isWorkflowRunnable, type UpdateWorkflowDetails, type Workflow } from "./types"

import { useWorkflowDetails } from "@/features/workflows/use-workflow-details"

type UpdateWorkflowFormValues = WorkflowConfigurationValues & {
    name: string
    cronExpression: string
    timezone: string
    maxConsecutiveJobFailuresAllowed: number

}

type WorkflowPayload = {
    endpoint?: string
    expected_status_code?: number
    headers?: Record<string, string | string[]>
    image?: string
    cmd?: string[]
    env?: Record<string, string>
    timeout?: string
}

interface UpdateWorkflowDialogProps {
    workflowId: string;
    open: boolean;
    onOpenChange: (_open: boolean) => void;
}

export function UpdateWorkflowDialog(props: UpdateWorkflowDialogProps) {
    return props.open ? <UpdateWorkflowForm key={props.workflowId} {...props} /> : null
}

function UpdateWorkflowForm({
    workflowId,
    open,
    onOpenChange
}: UpdateWorkflowDialogProps) {
    const [section, setSection] = useState("configuration")
    // The workflow version the form was initialized from. The retained
    // stored zone, conflict detection and the expected config_revision
    // sent on save all bind to this snapshot, never to the latest
    // fetched workflow: a background refresh must not change what a
    // dirty form may submit underneath the user.
    // Placeholder until the opening fetch lands; the form stays locked
    // until then and the snapshot sync below replaces it on that render.
    const [snapshot, setSnapshot] = useState<FormSnapshot>({ configRevision: 0, updatedAt: "", timezone: "UTC", payload: "" })
    const [dismissedConflict, setDismissedConflict] = useState<number | null>(null)
    const [ready, setReady] = useState(false)
    const {
        workflow,
        isLoading,
        fetchStatus,
        error,
        refetch,
        updateWorkflow,
        isUpdating
    } = useWorkflowDetails(workflowId);
    // The detail query serves stale cache first and refetches in the background.
    // Hold the form until that opening fetch settles successfully: a failed
    // refetch retains cached data and an offline fetch pauses with no error,
    // so unlocking on those would allow editing stale values.
    // The latch ignores later background polls.
    if (!ready && isWorkflowDetailsReady(fetchStatus, error)) setReady(true)

    // The stored zone the form was initialized with is retained through
    // validation even if the dashboard timezone catalog predates it
    // (newer server tzdata). Binding this to the snapshot rather than
    // the latest fetched zone keeps a dirty form submittable when a
    // background refresh shows another session changed the zone: the
    // picker still shows the snapshot zone, so validation must still
    // accept it. The conflict notice below makes the overwrite choice
    // explicit instead of blocking the edit in the form; saving with a
    // zone the server's wallcron catalog does not know yet is rejected
    // (InvalidArgument) until wallcron and the catalog catch up.
    const resolver = useMemo(
        () => zodResolver(updateWorkflowSchemaFor(snapshot.timezone)) as Resolver<UpdateWorkflowFormValues>,
        [snapshot.timezone],
    )
    const form = useForm<UpdateWorkflowFormValues>({
        resolver,
        defaultValues: {
            name: "",
            cronExpression: "*/5 * * * *",
            timezone: "UTC",
            maxConsecutiveJobFailuresAllowed: 3,
        },
        mode: "onBlur",
        shouldFocusError: false,
    });

    const { conflict, reloadLatest, keepEditing, adoptSavedRevision } = useFormSnapshotSync({
        workflow, form, snapshot, setSnapshot, dismissedConflict, setDismissedConflict,
    })
    const { saveConflict, setSaveConflict, loadingLatest, pendingReview, retryReview, submitUpdate } = useWorkflowUpdateSubmission({
        updateWorkflow, refetch, adoptSavedRevision, onOpenChange,
    })

    // While a refused save is being reviewed the form is frozen: the
    // overwrite choice must apply to exactly the edits shown against
    // the latest version. "Keep editing" unfreezes without discarding.
    const busy = isUpdating || loadingLatest
    const frozen = busy || saveConflict !== null
    const reloadAndClear = (latest: Workflow) => {
        reloadLatest(latest)
        setSaveConflict(null)
    }
    const keepEditingAndClear = (latest: Workflow) => {
        // Already reviewed this revision; don't re-raise the refresh
        // notice for it.
        keepEditing(latest)
        setSaveConflict(null)
    }

    const handleSubmit = (data: UpdateWorkflowFormValues, workflow: Workflow) => {
        // Serialize a replacement payload only when the configuration
        // section actually changed. An untouched section resubmits the
        // snapshot's stored payload byte for byte: reserializing the
        // form values would materialize defaults the stored payload
        // never carried (an API-created {"endpoint": ...} heartbeat
        // would gain expected_status_code and headers) and rewrite
        // header arrays, so a schedule- or name-only edit must not
        // touch the payload at all.
        const dirtyFields = form.formState.dirtyFields
        const configurationChanged = workflow.kind === "HEARTBEAT"
            ? dirtyFields.heartbeatPayload
            : dirtyFields.containerPayload
        submitUpdate({
            name: data.name,
            payload: configurationChanged
                ? serializeWorkflowPayload(workflow.kind, data)
                : snapshot.payload,
            schedule: {
                cron_expression: data.cronExpression,
                timezone: data.timezone,
            },
            max_consecutive_job_failures_allowed: data.maxConsecutiveJobFailuresAllowed,
            // Bound to the form snapshot, not the latest fetched
            // workflow: a refresh must not silently rebase the edits
            // onto a configuration the user never saw.
            expected_config_revision: snapshot.configRevision,
        })
    };

    return (
        <Dialog open={open} onOpenChange={(nextOpen) => { if (!isUpdating) onOpenChange(nextOpen) }}>
            <DialogContent className="flex max-h-[90dvh] flex-col overflow-clip p-0 sm:max-w-2xl">
                <WorkflowDialogHeader reviewing={saveConflict !== null} />

                {isLoading || !ready ? (
                    error && fetchStatus !== "fetching" ? (
                        <div className="flex flex-col items-center gap-3 my-8 px-6 text-center">
                            <p className="text-sm text-muted-foreground">Couldn&apos;t load the latest workflow data. Editing cached values could overwrite newer changes.</p>
                            <Button type="button" variant="outline" onClick={() => { void refetch() }}>
                                Retry
                            </Button>
                        </div>
                    ) : (
                        <div className="flex justify-center my-8">
                            <Loader2 className="h-8 w-8 animate-spin" />
                        </div>
                    )
                ) : workflow && (
                    <Form {...form}>
                        <form noValidate onSubmit={form.handleSubmit((data) => handleSubmit(data, workflow), (errors) => {
                            setSection(errors.name || errors.heartbeatPayload || errors.containerPayload ? "configuration" : "schedule")
                            requestAnimationFrame(() => { void form.trigger(undefined, { shouldFocus: true }) })
                        })} className="flex min-h-0 flex-col overflow-clip">
                            <WorkflowDialogNotices
                                saveConflict={saveConflict}
                                conflict={conflict}
                                terminated={Boolean(workflow.terminated_at)}
                                busy={busy}
                                loadingLatest={loadingLatest}
                                reviewPaused={loadingLatest && fetchStatus === "paused"}
                                pendingReview={pendingReview}
                                onRetryReview={retryReview}
                                submitUpdate={submitUpdate}
                                onReload={reloadAndClear}
                                onKeepEditing={keepEditingAndClear}
                            />
                            {/* During save-conflict review the form is frozen and
                                the footer only duplicates the review choices, so
                                both leave the layout: on a short landscape
                                viewport their fixed heights otherwise consume
                                the whole dialog and collapse the comparison to
                                zero height while Overwrite stays clickable.
                                The form stays mounted, so Keep editing restores
                                its values and selected section. */}
                            <Tabs value={section} onValueChange={setSection} className={saveConflict ? "hidden" : "min-h-0 shrink-[100] gap-0"}>
                                <div className="shrink-0 px-6 pb-4">
                                    <TabsList aria-label="Workflow settings" className="w-full">
                                        <TabsTrigger value="configuration" disabled={frozen}><Settings2 /> Configuration</TabsTrigger>
                                        <TabsTrigger value="schedule" disabled={frozen}><Clock3 /> Schedule</TabsTrigger>
                                    </TabsList>
                                </div>
                                <div className="min-h-0 overflow-y-auto px-6 pb-6">
                                    <fieldset disabled={frozen} className="min-w-0">
                                        <legend className="sr-only">Workflow settings</legend>
                                        <TabsContent value="configuration" forceMount className="data-[state=inactive]:hidden">
                                            <div className="flex flex-col gap-6">
                                                <FormField
                                                    control={form.control}
                                                    name="name"
                                                    render={({ field }) => (
                                                        <FormItem>
                                                            <FormLabel>Name</FormLabel>
                                                            <FormControl>
                                                                <Input placeholder="Workflow Name" {...field} />
                                                            </FormControl>
                                                            <FormMessage />
                                                        </FormItem>
                                                    )}
                                                />

                                                <WorkflowConfigurationFields kind={workflow.kind} />

                                            </div>
                                        </TabsContent>
                                        <TabsContent value="schedule" forceMount className="data-[state=inactive]:hidden">
                                            <WorkflowScheduleSection workflow={workflow} previewActive={section === "schedule"} />
                                        </TabsContent>
                                    </fieldset>
                                </div>
                            </Tabs>
                            <WorkflowDialogFooter
                                reviewing={saveConflict !== null}
                                busy={busy}
                                frozen={frozen}
                                isUpdating={isUpdating}
                                loadingLatest={loadingLatest}
                                onCancel={() => onOpenChange(false)}
                            />
                        </form>
                    </Form>
                )}
            </DialogContent>
        </Dialog>
    );
}

/**
 * Submits updates and owns the refused-save review state. A 409 means
 * the configuration moved since the snapshot and nothing was applied:
 * fetch the latest version for an explicit overwrite/reload choice,
 * never retry against it automatically.
 */
function useWorkflowUpdateSubmission({ updateWorkflow, refetch, adoptSavedRevision, onOpenChange }: {
    updateWorkflow: ReturnType<typeof useWorkflowDetails>["updateWorkflow"]
    refetch: ReturnType<typeof useWorkflowDetails>["refetch"]
    adoptSavedRevision: (_configRevision: number, _timezone: string, _payload: string) => void
    onOpenChange: (_open: boolean) => void
}) {
    const [saveConflict, setSaveConflict] = useState<SaveConflict | null>(null)
    const [loadingLatest, setLoadingLatest] = useState(false)
    const [pendingReview, setPendingReview] = useState<UpdateWorkflowDetails | null>(null)
    const reviewGeneration = useRef(0)

    const reviewLatest = async (submitted: UpdateWorkflowDetails) => {
        const generation = ++reviewGeneration.current
        setPendingReview(submitted)
        setLoadingLatest(true)
        // refetch resolves with the query result even on failure, but a
        // paused (offline) fetch does not settle until connectivity
        // returns. The dialog stays cancellable meanwhile and offers a
        // retry; a superseded attempt must not clear the newer one.
        await Promise.resolve(refetch())
            .then((result) => {
                if (generation !== reviewGeneration.current) return
                if (result?.data && !result.isError) {
                    setSaveConflict({ latest: result.data, submitted })
                } else {
                    toast.error("This workflow changed elsewhere, but the latest version couldn't be loaded. Your edits are kept; try saving again.")
                }
            })
            .finally(() => {
                if (generation === reviewGeneration.current) {
                    setLoadingLatest(false)
                    setPendingReview(null)
                }
            })
    }

    const retryReview = (submitted: UpdateWorkflowDetails) => {
        void reviewLatest(submitted)
    }

    const submitUpdate = (payload: UpdateWorkflowDetails) => {
        updateWorkflow(payload, {
            onSuccess: (configRevision) => {
                // Adopt the revision this save produced so a consecutive
                // save expects it instead of conflicting with itself.
                adoptSavedRevision(configRevision, payload.schedule.timezone, payload.payload)
                setSaveConflict(null)
                onOpenChange(false)
            },
            onConflict: () => { void reviewLatest(payload) },
        })
    }

    return { saveConflict, setSaveConflict, loadingLatest, pendingReview, retryReview, submitUpdate }
}

/**
 * Dialog header. During save-conflict review it compacts: the
 * description is redundant next to the review, and on narrow+short
 * viewports its wrapped lines are fixed height taken from the
 * comparison.
 */
function WorkflowDialogHeader({ reviewing }: { reviewing: boolean }) {
    return (
        <DialogHeader className={`shrink-0 px-6 pr-12 ${reviewing ? "pt-4" : "pt-6"}`}>
            <DialogTitle>Update workflow</DialogTitle>
            <DialogDescription className={reviewing ? "hidden" : undefined}>
                Edit your configuration or schedule, then save your changes.
            </DialogDescription>
        </DialogHeader>
    )
}

// Shared amber notice styling for the dialog's alert banners; each
// banner adds only its layout classes.
const amberNoticeClassName =
    "mx-6 mb-4 rounded-xl border border-amber-500/20 bg-amber-500/10 px-4 py-3 text-sm text-amber-600 dark:text-amber-400"

function WorkflowDialogNotices({ saveConflict, conflict, terminated, busy, loadingLatest, reviewPaused, pendingReview, onRetryReview, submitUpdate, onReload, onKeepEditing }: {
    saveConflict: SaveConflict | null
    conflict: Workflow | null
    terminated: boolean
    busy: boolean
    loadingLatest: boolean
    reviewPaused: boolean
    pendingReview: UpdateWorkflowDetails | null
    onRetryReview: (_submitted: UpdateWorkflowDetails) => void
    submitUpdate: (_payload: UpdateWorkflowDetails) => void
    onReload: (_latest: Workflow) => void
    onKeepEditing: (_latest: Workflow) => void
}) {
    return (
        <>
            {saveConflict ? (
                <WorkflowSaveConflictNotice
                    conflict={saveConflict}
                    disabled={busy}
                    busyLabel={loadingLatest ? "Loading latest…" : "Saving…"}
                    reviewPaused={reviewPaused && pendingReview ? () => onRetryReview(pendingReview) : null}
                    onOverwrite={() => submitUpdate({
                        ...saveConflict.submitted,
                        expected_config_revision: saveConflict.latest.config_revision,
                    })}
                    onReload={() => onReload(saveConflict.latest)}
                    onKeepEditing={() => onKeepEditing(saveConflict.latest)}
                />
            ) : conflict && !loadingLatest && (
                <WorkflowConflictNotice
                    disabled={busy}
                    onReload={() => onReload(conflict)}
                    onKeepEditing={() => onKeepEditing(conflict)}
                />
            )}
            {/* A paused re-review during save-conflict review renders
                inside the comparison scroll region instead of stacking
                another fixed-height banner above it. */}
            {reviewPaused && pendingReview && !saveConflict && (
                <div role="alert" className={`${amberNoticeClassName} flex shrink-0 items-center justify-between gap-3`}>
                    <p>This workflow changed elsewhere, but loading the latest version is paused while you are offline. Your edits are kept.</p>
                    <Button type="button" variant="outline" size="sm" onClick={() => onRetryReview(pendingReview)}>
                        Retry
                    </Button>
                </div>
            )}
            {/* During save-conflict review the termination warning moves
                inside the comparison's scroll region (see below) instead
                of taking fixed height from it. */}
            {terminated && !saveConflict && (
                <div role="alert" className={`${amberNoticeClassName} shrink-0`}>
                    <p>This workflow is terminated. Saving your changes will reactivate it.</p>
                </div>
            )}
        </>
    )
}

function WorkflowDialogFooter({ reviewing, busy, frozen, isUpdating, loadingLatest, onCancel }: {
    reviewing: boolean
    busy: boolean
    frozen: boolean
    isUpdating: boolean
    loadingLatest: boolean
    onCancel: () => void
}) {
    // Hidden during save-conflict review: Cancel/Save only duplicate
    // the review choices, and their fixed height is taken from the
    // comparison on short viewports.
    if (reviewing) return null
    return (
        <>
        <Separator />
        <DialogFooter className="grid shrink-0 grid-cols-2 items-center gap-2 px-4 py-4 sm:gap-4 sm:px-6">
            <Button
                type="button"
                variant="outline"
                onClick={onCancel}
                disabled={isUpdating}
                className="w-full"
            >
                Cancel
            </Button>
            <Button
                type="submit"
                disabled={frozen}
                className="w-full"
            >
                {busy && <Loader2 className="h-4 w-4 animate-spin" />}
                {isUpdating ? "Saving…" : loadingLatest ? "Loading latest…" : "Save changes"}
            </Button>
        </DialogFooter>
        </>
    )
}

type FormSnapshot = { configRevision: number, updatedAt: string, timezone: string, payload: string }

type SaveConflict = { latest: Workflow, submitted: UpdateWorkflowDetails }

function snapshotOf(workflow: Workflow): FormSnapshot {
    return {
        configRevision: workflow.config_revision,
        updatedAt: workflow.updated_at,
        timezone: workflow.schedule.timezone,
        payload: workflow.payload,
    }
}

function snapshotKey(snapshot: FormSnapshot) {
    return `${snapshot.configRevision}:${snapshot.updatedAt}`
}

/**
 * Keeps the form snapshot in step with the fetched workflow. The detail
 * query serves stale cache first (30s staleTime) and refetches in the
 * background: follow it while pristine so saving can't silently
 * overwrite a workflow that changed elsewhere, and never clobber user
 * edits. A dirty form keeps its snapshot instead.
 *
 * Conflict detection keys on config_revision, not updated_at: a build
 * finishing or a failure count moves updated_at without touching the
 * editable configuration, so it must not warn (or block the save,
 * whose expected revision still matches). A canonical configuration
 * change bumps the revision, and so does termination, so a stale save
 * cannot silently reactivate a workflow terminated elsewhere: both
 * warn here and go through the same refused-save review. Reloading
 * discards the edits for the latest version; dismissing keeps editing
 * (and the snapshot's retained-zone allowance) until a still newer
 * revision arrives, and the save then goes through the explicit
 * overwrite review.
 */
function useFormSnapshotSync({ workflow, form, snapshot, setSnapshot, dismissedConflict, setDismissedConflict }: {
    workflow: Workflow | undefined
    form: UseFormReturn<UpdateWorkflowFormValues>
    snapshot: FormSnapshot
    setSnapshot: Dispatch<SetStateAction<FormSnapshot>>
    dismissedConflict: number | null
    setDismissedConflict: Dispatch<SetStateAction<number | null>>
}) {
    // Adjusting during render (like the ready latch in the dialog)
    // keeps the resolver's retained zone in step with the snapshot the
    // effect below initializes the form from. useFormState subscribes
    // to the dirty flag: form.formState read during render can be
    // stale, which would follow a refresh over unsaved edits.
    const { isDirty } = useFormState({ control: form.control })
    if (workflow && !isDirty
        && (snapshot.configRevision !== workflow.config_revision
            || snapshot.updatedAt !== workflow.updated_at)) {
        setSnapshot(snapshotOf(workflow))
    }

    const initializedFor = useRef<string | null>(null)
    useEffect(() => {
        if (!workflow) return;
        if (snapshot.configRevision !== workflow.config_revision
            || snapshot.updatedAt !== workflow.updated_at) return;
        if (initializedFor.current === snapshotKey(snapshot)) return;
        initializedFor.current = snapshotKey(snapshot);
        initializeWorkflowForm(workflow, form);
    }, [workflow, form, snapshot]);

    // A newer configuration arrived while the form holds unsaved edits.
    // Saving with the snapshot revision will be refused, so the dialog
    // says so up front and offers reloading it.
    const conflict = workflow !== undefined
        && workflow.config_revision !== snapshot.configRevision
        && isDirty
        && dismissedConflict !== workflow.config_revision
        ? workflow
        : null
    const reloadLatest = (latest: Workflow) => {
        setDismissedConflict(null);
        const next = snapshotOf(latest)
        // Initialize directly, discarding the dirty edits, rather than
        // relying on the effect matching the fetched workflow: the
        // latest version here may come from the post-409 fetch.
        initializedFor.current = snapshotKey(next);
        setSnapshot(next);
        initializeWorkflowForm(latest, form);
    }
    const keepEditing = (latest: Workflow) => setDismissedConflict(latest.config_revision)
    // The revision a successful save produced becomes the snapshot's,
    // with the submitted zone as the retained zone and the submitted
    // payload as the stored one, so a consecutive schedule-only save
    // preserves what the first save wrote instead of reverting to the
    // payload loaded before it. Marking it initialized keeps the
    // effect from re-loading the form from the pre-save cached
    // workflow under the new revision.
    const adoptSavedRevision = (configRevision: number, timezone: string, payload: string) => {
        const next = { ...snapshot, configRevision, timezone, payload }
        initializedFor.current = snapshotKey(next)
        setSnapshot(next)
    }
    return { conflict, reloadLatest, keepEditing, adoptSavedRevision }
}

function WorkflowScheduleSection({ workflow, previewActive }: { workflow: Workflow; previewActive: boolean }) {
    // The preview must not claim a run for a non-runnable workflow.
    const runnable = isWorkflowRunnable(workflow)
    return (
        <div className="flex flex-col gap-6">
            <div className="flex flex-col gap-1">
                <h3 className="font-semibold">Schedule & failure handling</h3>
                <p className="text-sm text-muted-foreground">{runnable
                    ? "Choose how often this workflow runs and when to pause after failures."
                    : "Choose the configured schedule and when to pause after failures."}</p>
            </div>
            <WorkflowScheduleFields runnable={runnable} previewActive={previewActive} />
            <WorkflowNumberField name="maxConsecutiveJobFailuresAllowed" />
        </div>
    )
}

function WorkflowConflictNotice({ disabled, onReload, onKeepEditing }: {
    disabled: boolean
    onReload: () => void
    onKeepEditing: () => void
}) {
    return (
        <div role="alert" className={`${amberNoticeClassName} flex min-h-0 flex-col gap-3`}>
            <p className="min-h-0 overflow-y-auto">This workflow changed elsewhere while you were editing. Your edits are kept, but saving won&apos;t overwrite the newer version automatically: you&apos;ll be asked to review it and explicitly overwrite, or reload to discard your edits and load the latest version.</p>
            <div className="flex shrink-0 flex-wrap gap-2">
                <Button type="button" variant="outline" size="sm" onClick={onReload} disabled={disabled}>
                    Reload latest
                </Button>
                <Button type="button" variant="ghost" size="sm" onClick={onKeepEditing} disabled={disabled}>
                    Keep editing
                </Button>
            </div>
        </div>
    )
}

/**
 * Review for a save the server refused with 409. Shows what the latest
 * version holds against the edits that were refused, field by field,
 * and only resubmits against the fresh revision when the user
 * explicitly chooses to overwrite. Reloading discards the edits;
 * keeping editing unfreezes the form without applying anything, and
 * the next save is refused again until one of the other choices.
 */
function WorkflowSaveConflictNotice({ conflict, disabled, busyLabel, reviewPaused, onOverwrite, onReload, onKeepEditing }: {
    conflict: SaveConflict
    disabled: boolean
    busyLabel: string
    reviewPaused: (() => void) | null
    onOverwrite: () => void
    onReload: () => void
    onKeepEditing: () => void
}) {
    const { latest, submitted } = conflict
    const rows = [
        { label: "Name", latest: latest.name, yours: submitted.name },
        { label: "Schedule", latest: latest.schedule.cron_expression, yours: submitted.schedule.cron_expression },
        { label: "Timezone", latest: latest.schedule.timezone, yours: submitted.schedule.timezone },
        {
            label: "Max consecutive failures allowed",
            latest: String(latest.max_consecutive_job_failures_allowed),
            yours: String(submitted.max_consecutive_job_failures_allowed),
        },
        // Payload contents can carry secrets; only say that it differs.
        // Compared as canonical JSON text, not raw strings: a stored
        // payload the server reserialized in another key order is the
        // same configuration the form submitted, not a change
        // elsewhere, while a respelled numeric token (1 vs 1.0) is a
        // change, exactly as the server compares payloads.
        ...(!workflowPayloadsEqual(latest.payload, submitted.payload)
            ? [{ label: "Configuration", latest: "Changed elsewhere", yours: "Your edited configuration" }]
            : []),
    ].filter((row) => row.latest !== row.yours)
    return (
        // The dialog clips at 90dvh and the form is frozen until this
        // review is resolved, so the notice takes the dialog body over
        // (the frozen form and footer are hidden): it flexes into the
        // height the header leaves, the explanation and comparison
        // scroll inside it, and the resolution actions stay visible
        // below. Without the takeover, the fixed sections alone exceed
        // a short landscape dialog and the comparison collapses to
        // zero height while Overwrite remains clickable.
        <div role="alert" aria-busy={disabled} className={`${amberNoticeClassName} flex min-h-0 flex-1 flex-col gap-3`}>
            {/* Focusable so keyboard users can scroll the comparison
                before choosing: it contains only text, and the pinned
                actions below it are outside the scroll region. */}
            <div
                tabIndex={0}
                aria-label="Latest version compared with your edits"
                className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto rounded-sm outline-none focus-visible:ring-2 focus-visible:ring-amber-500/60"
            >
                <p>
                    <strong>Your save was not applied.</strong> This workflow changed elsewhere since you loaded it.
                    Review the latest version against your edits: overwriting replaces the latest version with your
                    edits, and reloading discards your edits.
                </p>
                {latest.terminated_at && (
                    <p><strong>This workflow is terminated. Saving your changes will reactivate it.</strong></p>
                )}
                {reviewPaused && (
                    <p>
                        This workflow changed elsewhere, but loading the latest version is paused while you are
                        offline. Your edits are kept.{" "}
                        <Button type="button" variant="outline" size="sm" onClick={reviewPaused}>
                            Retry
                        </Button>
                    </p>
                )}
                {rows.length > 0 ? (
                    <dl className="flex flex-col gap-2">
                        {rows.map((row) => (
                            <div key={row.label} className="flex flex-col gap-0.5">
                                <dt className="font-medium">{row.label}</dt>
                                <dd className="wrap-anywhere">Latest: {row.latest}</dd>
                                <dd className="wrap-anywhere">Your edits: {row.yours}</dd>
                            </div>
                        ))}
                    </dl>
                ) : (
                    <p>The latest version matches your edits in every field shown here.</p>
                )}
            </div>
            {/* Two action rows at most: Overwrite spans the width and
                Reload/Keep editing share the second row, instead of
                three stacked rows on narrow viewports squeezing the
                comparison back to zero height. */}
            <div className="grid shrink-0 grid-cols-2 gap-2">
                <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={onOverwrite}
                    disabled={disabled}
                    aria-label="Overwrite latest"
                    className="col-span-2"
                >
                    {disabled ? <><Loader2 className="h-4 w-4 animate-spin" />{busyLabel}</> : "Overwrite latest"}
                </Button>
                <Button type="button" variant="outline" size="sm" onClick={onReload} disabled={disabled}>
                    Reload latest
                </Button>
                <Button type="button" variant="ghost" size="sm" onClick={onKeepEditing} disabled={disabled}>
                    Keep editing
                </Button>
            </div>
        </div>
    )
}

function initializeWorkflowForm(workflow: Workflow, form: UseFormReturn<UpdateWorkflowFormValues>) {
    const parsedPayload = workflow.payload ? (JSON.parse(workflow.payload) as WorkflowPayload) : {}

    if (workflow.kind === "HEARTBEAT") {
        // A stored header value is a string or an array of strings;
        // expand an array to one row per value so the form schema
        // (string values) accepts it. The untouched payload is
        // resubmitted verbatim on save, and a configuration edit
        // serializes repeated names back to an array.
        const headers = parsedPayload.headers
            ? Object.entries(parsedPayload.headers).flatMap(([key, value]) =>
                (Array.isArray(value) ? value : [value]).map((headerValue) => ({
                    id: crypto.randomUUID(),
                    key,
                    value: headerValue,
                })),
            )
            : []

        form.setValue("heartbeatPayload", {
            endpoint: parsedPayload.endpoint || "",
            expectedStatusCode: parsedPayload.expected_status_code || 200,
            headers,
            timeout: parsedPayload.timeout || "",
        })
    } else {
        let envArray: string[] = []
        if (parsedPayload.env && typeof parsedPayload.env === "object") {
            envArray = Object.entries(parsedPayload.env).map(([key, value]) => `${key}=${value}`)
        }

        form.setValue("containerPayload", {
            image: parsedPayload.image || "",
            cmd: parsedPayload.cmd || [],
            cmdIds: (parsedPayload.cmd || []).map(() => crypto.randomUUID()),
            env: envArray,
            envIds: envArray.map(() => crypto.randomUUID()),
            timeout: parsedPayload.timeout || "",
        })
    }

    form.reset({
        name: workflow.name,
        cronExpression: workflow.schedule.cron_expression,
        timezone: workflow.schedule.timezone,
        maxConsecutiveJobFailuresAllowed: workflow.max_consecutive_job_failures_allowed,
        ...(workflow.kind === "HEARTBEAT"
            ? {
                heartbeatPayload: form.getValues("heartbeatPayload"),
            }
            : {}),
        ...(workflow.kind === "CONTAINER"
            ? {
                containerPayload: form.getValues("containerPayload"),
            }
            : {}),
    })
}
