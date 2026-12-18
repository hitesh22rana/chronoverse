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
import { serializeWorkflowPayload, type WorkflowConfigurationValues } from "./workflow-form-values"
import { isWorkflowDetailsReady } from "./workflow-query-state"

import type { Workflow } from "./types"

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
    headers?: Record<string, string>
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
    // stored zone and conflict detection bind to this snapshot, never to
    // the latest fetched workflow: a background refresh must not change
    // what a dirty form may submit underneath the user.
    const [snapshot, setSnapshot] = useState<FormSnapshot>(null)
    const [dismissedConflict, setDismissedConflict] = useState<string | null>(null)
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
    // explicit instead of blocking the edit.
    const resolver = useMemo(
        () => zodResolver(updateWorkflowSchemaFor(snapshot?.timezone)) as Resolver<UpdateWorkflowFormValues>,
        [snapshot?.timezone],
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

    const { conflict, reloadLatest, keepEditing } = useFormSnapshotSync({
        workflow, form, snapshot, setSnapshot, dismissedConflict, setDismissedConflict,
    })

    const handleSubmit = (data: UpdateWorkflowFormValues, workflow: Workflow) => {
        updateWorkflow({
            name: data.name,
            payload: serializeWorkflowPayload(workflow.kind, data),
            cron_expression: data.cronExpression,
            timezone: data.timezone,
            max_consecutive_job_failures_allowed: data.maxConsecutiveJobFailuresAllowed
        }, () => onOpenChange(false))
    };

    return (
        <Dialog open={open} onOpenChange={(nextOpen) => { if (!isUpdating) onOpenChange(nextOpen) }}>
            <DialogContent className="flex max-h-[90dvh] flex-col overflow-clip p-0 sm:max-w-2xl">
                <DialogHeader className="shrink-0 px-6 pt-6 pr-12">
                    <DialogTitle>Update workflow</DialogTitle>
                    <DialogDescription>
                        Edit your configuration or schedule, then save your changes.
                    </DialogDescription>
                </DialogHeader>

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
                            {conflict && (
                                <WorkflowConflictNotice
                                    disabled={isUpdating}
                                    onReload={() => reloadLatest(conflict)}
                                    onKeepEditing={() => keepEditing(conflict)}
                                />
                            )}
                            <Tabs value={section} onValueChange={setSection} className="min-h-0 gap-0">
                                <div className="shrink-0 px-6 pb-4">
                                    <TabsList aria-label="Workflow settings" className="w-full">
                                        <TabsTrigger value="configuration" disabled={isUpdating}><Settings2 /> Configuration</TabsTrigger>
                                        <TabsTrigger value="schedule" disabled={isUpdating}><Clock3 /> Schedule</TabsTrigger>
                                    </TabsList>
                                </div>
                                <div className="min-h-0 overflow-y-auto px-6 pb-6">
                                    <fieldset disabled={isUpdating} className="min-w-0">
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
                                            <WorkflowScheduleSection workflow={workflow} />
                                        </TabsContent>
                                    </fieldset>
                                </div>
                            </Tabs>
                            <Separator />
                            <DialogFooter className="grid shrink-0 grid-cols-2 items-center gap-2 px-4 py-4 sm:gap-4 sm:px-6">
                                <Button
                                    type="button"
                                    variant="outline"
                                    onClick={() => onOpenChange(false)}
                                    disabled={isUpdating}
                                    className="w-full"
                                >
                                    Cancel
                                </Button>
                                <Button
                                    type="submit"
                                    disabled={isUpdating}
                                    className="w-full"
                                >
                                    {isUpdating && <Loader2 className="h-4 w-4 animate-spin" />}
                                    {isUpdating ? "Saving…" : "Save changes"}
                                </Button>
                            </DialogFooter>
                        </form>
                    </Form>
                )}
            </DialogContent>
        </Dialog>
    );
}

type FormSnapshot = { updatedAt: string, timezone: string } | null

/**
 * Keeps the form snapshot in step with the fetched workflow. The detail
 * query serves stale cache first (30s staleTime) and refetches in the
 * background: follow it while pristine so saving can't silently
 * overwrite a workflow that changed elsewhere, and never clobber user
 * edits. A dirty form keeps its snapshot and surfaces the conflict
 * instead; reloading discards the edits for the latest version, and
 * dismissing keeps editing (and the snapshot's retained-zone
 * allowance) until a still newer version arrives.
 */
function useFormSnapshotSync({ workflow, form, snapshot, setSnapshot, dismissedConflict, setDismissedConflict }: {
    workflow: Workflow | undefined
    form: UseFormReturn<UpdateWorkflowFormValues>
    snapshot: FormSnapshot
    setSnapshot: Dispatch<SetStateAction<FormSnapshot>>
    dismissedConflict: string | null
    setDismissedConflict: Dispatch<SetStateAction<string | null>>
}) {
    // Adjusting during render (like the ready latch in the dialog)
    // keeps the resolver's retained zone in step with the snapshot the
    // effect below initializes the form from. useFormState subscribes
    // to the dirty flag: form.formState read during render can be
    // stale, which would follow a refresh over unsaved edits.
    const { isDirty } = useFormState({ control: form.control })
    if (workflow && snapshot?.updatedAt !== workflow.updated_at
        && (snapshot === null || !isDirty)) {
        setSnapshot({ updatedAt: workflow.updated_at, timezone: workflow.timezone })
    }

    const initializedFor = useRef<string | null>(null)
    useEffect(() => {
        if (!workflow || snapshot?.updatedAt !== workflow.updated_at) return;
        if (initializedFor.current === snapshot.updatedAt) return;
        initializedFor.current = snapshot.updatedAt;
        initializeWorkflowForm(workflow, form);
    }, [workflow, form, snapshot]);

    // A newer saved version arrived while the form holds unsaved edits.
    // Saving would overwrite that version with the snapshot-based form,
    // so the dialog says so and offers reloading it.
    const conflict = snapshot !== null
        && workflow !== undefined
        && workflow.updated_at !== snapshot.updatedAt
        && isDirty
        && dismissedConflict !== workflow.updated_at
        ? workflow
        : null
    const reloadLatest = (latest: Workflow) => {
        setDismissedConflict(null);
        // The effect above initializes the form from the new snapshot,
        // discarding the dirty edits.
        setSnapshot({ updatedAt: latest.updated_at, timezone: latest.timezone });
    }
    const keepEditing = (latest: Workflow) => setDismissedConflict(latest.updated_at)
    return { conflict, reloadLatest, keepEditing }
}

function WorkflowScheduleSection({ workflow }: { workflow: Workflow }) {
    // Only a completed, non-terminated workflow runs on its schedule;
    // the preview must not claim a run for any other build.
    const runnable = workflow.build_status === "COMPLETED" && !workflow.terminated_at
    return (
        <div className="flex flex-col gap-6">
            <div className="flex flex-col gap-1">
                <h3 className="font-semibold">Schedule & failure handling</h3>
                <p className="text-sm text-muted-foreground">{runnable
                    ? "Choose how often this workflow runs and when to pause after failures."
                    : "Choose the configured schedule and when to pause after failures."}</p>
            </div>
            <WorkflowScheduleFields runnable={runnable} />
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
        <div role="alert" className="mx-6 mb-4 flex shrink-0 flex-col gap-3 rounded-xl border border-amber-500/20 bg-amber-500/10 px-4 py-3 text-sm text-amber-600 dark:text-amber-400">
            <p>This workflow changed elsewhere while you were editing. Your edits are kept, but saving will overwrite the newer version. Reload to discard your edits and load the latest version.</p>
            <div className="flex gap-2">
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
        const headers = parsedPayload.headers
            ? Object.entries(parsedPayload.headers).map(([key, value]) => ({
                id: crypto.randomUUID(),
                key,
                value,
            }))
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
        cronExpression: workflow.cron_expression,
        timezone: workflow.timezone,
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
