"use client"

import { useMemo, useState } from "react"
import { useFormContext, useFormState, useWatch } from "react-hook-form"
import { Plus, Trash2 } from "lucide-react"
import { FormControl, FormDescription, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form"
import { Input } from "@/components/ui/input"
import { Button } from "@/components/ui/button"
import { Label } from "@/components/ui/label"
import {
    Select,
    SelectContent,
    SelectItem,
    SelectTrigger,
    SelectValue,
} from "@/components/ui/select"
import {
    canBrowserPreviewTimezone,
    canonicalizeTimezone,
    cronPresets,
    cronScheduleNeverOccursMessage,
    cronScheduleOccurrenceWarningMessage,
    cronSchedulePreviewUnavailableMessage,
    cronScheduleRetainedTimezoneMessage,
    cronDayRuleExplanation,
    describeCronExpression,
    hasCronCalendarOccurrence,
    isValidTimezone,
    presetForCronExpression,
    timezoneOptions,
    validateCronExpressionSyntax,
    validateTimezone,
    type CronPreset,
} from "./cron-schedule"
import { formatNextCronOccurrence } from "./workflow-schedule"
import { useMinuteTick } from "./use-minute-tick"

const numberFields = {
    "heartbeatPayload.expectedStatusCode": {
        label: "Expected Status Code", min: 100, max: 599,
        description: "The HTTP status code expected from the endpoint (default: 200)",
    },
    maxConsecutiveJobFailuresAllowed: {
        label: "Max consecutive failures allowed", min: 3, max: undefined,
        description: "Maximum number of consecutive failures before the workflow is auto-disabled (default: 3).",
    },
}

export function WorkflowNumberField({ name }: { name: keyof typeof numberFields }) {
    const { control } = useFormContext()
    const { label, min, max, description } = numberFields[name]
    return (
        <FormField control={control} name={name} render={({ field }) => (
            <FormItem>
                <FormLabel>{label}</FormLabel>
                <FormControl>
                    <Input type="number" min={min} max={max} {...field}
                        value={field.value === undefined ? "" : field.value}
                        onChange={(e) => field.onChange(e.target.value === "" ? "" : Number(e.target.value))}
                    />
                </FormControl>
                <FormDescription>{description}</FormDescription>
                <FormMessage />
            </FormItem>
        )} />
    )
}

/**
 * Schedule preset, cron expression and timezone, with a schedule preview.
 * The preset is derived from the expression, so editing the expression by
 * hand (or loading a stored workflow) always shows the matching preset;
 * choosing Custom only reveals that the expression is edited directly.
 * `runnable` is the prospective context: a workflow being created, or an
 * existing completed, non-terminated one, runs on the schedule and
 * previews its next cron occurrence. Anything else (a terminated or
 * not-yet-completed build in the update dialog) only has a configured
 * schedule, as on the workflow card and details, so the preview claims
 * neither that it runs nor a next occurrence.
 */
export function WorkflowScheduleFields({ runnable = true }: { runnable?: boolean }) {
    const form = useFormContext()
    const [cronExpression = "", timezone = ""] = useWatch({
        control: form.control,
        name: ["cronExpression", "timezone"],
    }) as [string, string]
    const [timezoneOpen, setTimezoneOpen] = useState(false)
    // Choosing Custom sticks only until the expression itself changes to a
    // preset (typed, or a form reset/re-init to stored values, which also
    // replaces the form defaults). Track both so neither leaves a stale
    // Custom label on a preset expression.
    const { defaultValues } = useFormState({ control: form.control })
    const defaultCronExpression = defaultValues?.cronExpression as string | undefined
    const defaultTimezone = defaultValues?.timezone as string | undefined
    const [customChoice, setCustomChoice] = useState({
        chosen: false,
        expression: cronExpression,
        defaultExpression: defaultCronExpression,
    })
    if (customChoice.expression !== cronExpression || customChoice.defaultExpression !== defaultCronExpression) {
        const reset = customChoice.defaultExpression !== defaultCronExpression
        setCustomChoice({
            chosen: !reset && customChoice.chosen && presetForCronExpression(cronExpression) === "custom",
            expression: cronExpression,
            defaultExpression: defaultCronExpression,
        })
    }
    const preset: CronPreset = customChoice.chosen ? "custom" : presetForCronExpression(cronExpression)
    const zones = useMemo(
        () => timezoneOptions(canonicalizeTimezone(timezone, defaultTimezone), defaultTimezone),
        [timezone, defaultTimezone],
    )

    const now = useMinuteTick()

    const preview = useMemo(() => {
        if (validateCronExpressionSyntax(cronExpression) || validateTimezone(timezone, defaultTimezone)) return null
        const zone = canonicalizeTimezone(timezone)
        // A schedule with no next occurrence here must not be previewed
        // as running, but only a calendar-impossible one (February 30)
        // is definitively never-running, and the schema reports that as
        // a field error on submit. One whose occurrences all fall in a
        // spring-forward gap in this zone, as far as the browser's
        // timezone data knows, gets an advisory warning instead: that
        // data can lag the server's, so saving stays allowed and the
        // server confirms or rejects the schedule on save.
        if (!hasCronCalendarOccurrence(cronExpression)) {
            return cronScheduleNeverOccursMessage(zone)
        }
        // A retained stored zone outside the catalog may be rejected
        // by the server, so it gets its own advisory before the
        // browser-preview check below.
        if (!isValidTimezone(timezone)) {
            return cronScheduleRetainedTimezoneMessage(zone)
        }
        // A catalog zone this browser's Intl data cannot resolve (added
        // in a newer tzdata than the browser's) cannot be previewed,
        // but it is valid for the server and saving stays allowed.
        if (!canBrowserPreviewTimezone(zone)) {
            return cronSchedulePreviewUnavailableMessage(zone)
        }
        const next = formatNextCronOccurrence(cronExpression, zone, now)
        if (!next) return cronScheduleOccurrenceWarningMessage(zone)
        const schedule = `${describeCronExpression(cronExpression)} (${zone})`
        const dayRule = cronDayRuleExplanation(cronExpression)
        const dayRuleText = dayRule ? ` ${dayRule}` : ""
        return runnable
            ? `Runs ${schedule}. Next cron occurrence: ${next} (${zone}).${dayRuleText} Preview uses your browser's timezone data; the server confirms the schedule on save.`
            : `Configured schedule: ${schedule}.${dayRuleText}`
    }, [cronExpression, timezone, defaultTimezone, now, runnable])

    const choosePreset = (value: CronPreset) => {
        const expression = cronPresets.find((candidate) => candidate.value === value)?.expression
        setCustomChoice({
            chosen: value === "custom",
            expression: expression ?? cronExpression,
            defaultExpression: defaultCronExpression,
        })
        if (expression) {
            form.setValue("cronExpression", expression, { shouldDirty: true, shouldTouch: true, shouldValidate: true })
        }
    }

    return (
        <>
            <div className="grid gap-2">
                <Label id="workflow-schedule-preset-label">Schedule preset</Label>
                <Select value={preset} onValueChange={(value) => choosePreset(value as CronPreset)}>
                    <SelectTrigger
                        id="workflow-schedule-preset"
                        className="w-full"
                        aria-labelledby="workflow-schedule-preset-label"
                        aria-describedby="workflow-schedule-preset-description"
                    >
                        <SelectValue placeholder="Choose a schedule" />
                    </SelectTrigger>
                    <SelectContent>
                        {cronPresets.map((candidate) => (
                            <SelectItem key={candidate.value} value={candidate.value}>
                                {candidate.label}
                            </SelectItem>
                        ))}
                    </SelectContent>
                </Select>
                <p id="workflow-schedule-preset-description" className="text-muted-foreground text-sm">
                    How often to run this workflow. Choose Custom to write your own cron expression.
                </p>
            </div>

            <FormField control={form.control} name="cronExpression" render={({ field }) => (
                <FormItem>
                    <FormLabel>Cron expression</FormLabel>
                    <FormControl>
                        <Input
                            className="font-mono"
                            placeholder="*/15 * * * *"
                            autoComplete="off"
                            spellCheck={false}
                            {...field}
                            value={field.value || ""}
                        />
                    </FormControl>
                    <FormDescription>
                        Five fields: minute, hour, day of month, month, day of week
                        (e.g. &quot;0 9 * * MON-FRI&quot;), or a descriptor such as @daily.
                    </FormDescription>
                    <FormMessage />
                </FormItem>
            )} />

            <FormField control={form.control} name="timezone" render={({ field }) => (
                <FormItem>
                    <FormLabel id="workflow-timezone-label">Timezone</FormLabel>
                    <Select
                        value={canonicalizeTimezone(field.value || "UTC")}
                        onValueChange={field.onChange}
                        open={timezoneOpen}
                        onOpenChange={setTimezoneOpen}
                    >
                        <FormControl>
                            <SelectTrigger
                                className="w-full"
                                aria-labelledby="workflow-timezone-label"
                                ref={field.ref}
                                onBlur={field.onBlur}
                            >
                                <SelectValue placeholder="Select a timezone" />
                            </SelectTrigger>
                        </FormControl>
                        <SelectContent>
                            {/* Hundreds of zones: only mount them while open,
                                keeping the current value mounted so the
                                trigger still shows its label. */}
                            {(timezoneOpen ? zones : [canonicalizeTimezone(field.value || "UTC")]).map((zone) => (
                                <SelectItem key={zone} value={zone}>{zone}</SelectItem>
                            ))}
                        </SelectContent>
                    </Select>
                    <FormDescription>
                        The cron expression is evaluated as wall-clock time in this timezone.
                    </FormDescription>
                    <FormMessage />
                </FormItem>
            )} />

            {/* Not aria-live: the preview changes on every keystroke and
                minute tick, which would announce constantly. */}
            {preview && (
                <p className="text-muted-foreground text-sm">{preview}</p>
            )}
        </>
    )
}

const containerLists = {
    cmd: { title: "Command", label: "Command argument", add: "Add argument", placeholder: "sh -c 'echo hello'", description: "Optional command and arguments to run in the container" },
    env: { title: "Environment variables", label: "Environment variable", add: "Add variable", placeholder: "MY_ENV=VALUE", description: "Optional environment variables to set in the container" },
}

export function ContainerListField({ name, values, ids }: { name: "cmd" | "env", values: string[], ids: string[] }) {
    const form = useFormContext()
    const labels = containerLists[name]
    return (
        <div className="space-y-2">
            <div className="text-sm font-medium">
                {labels.title} (optional)
                <Button type="button" variant="outline" size="sm" className="ml-2" onClick={() => {
                    form.setValue(`containerPayload.${name}`, [...values, ""], { shouldDirty: true })
                    form.setValue(`containerPayload.${name}Ids`, [...ids, crypto.randomUUID()], { shouldDirty: true })
                }}>
                    <Plus className="mr-1 h-3 w-3" /> {labels.add}
                </Button>
            </div>
            <p className="text-muted-foreground text-sm">{labels.description}</p>
            {values.map((_, index) => (
                <div key={ids[index]} className="flex items-center gap-2 mt-2">
                    <FormField control={form.control} name={`containerPayload.${name}.${index}`} render={({ field }) => (
                        <FormItem className="flex-1">
                            <FormLabel className="sr-only">{labels.label} {index + 1}</FormLabel>
                            <FormControl><Input placeholder={labels.placeholder} {...field} value={field.value || ""} /></FormControl>
                            <FormMessage />
                        </FormItem>
                    )} />
                    <Button type="button" variant="ghost" size="sm" onClick={() => {
                        form.setValue(`containerPayload.${name}`, values.filter((_, i) => i !== index), { shouldDirty: true })
                        form.setValue(`containerPayload.${name}Ids`, ids.filter((_, i) => i !== index), { shouldDirty: true })
                    }}>
                        <Trash2 className="h-4 w-4" />
                        <span className="sr-only">Remove {labels.label.toLowerCase()} {index + 1}</span>
                    </Button>
                </div>
            ))}
        </div>
    )
}
