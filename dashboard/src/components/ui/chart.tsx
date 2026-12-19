"use client"

import * as React from "react"
import * as RechartsPrimitive from "@/components/ui/recharts"
import type { TooltipValueType } from "@/components/ui/recharts"

import { cn } from "@/lib/utils"

// Format: { THEME_NAME: CSS_SELECTOR }
const THEMES = { light: "", dark: ".dark" } as const

const INITIAL_DIMENSION = { width: 320, height: 200 } as const
type TooltipNameType = number | string

export type ChartConfig = Record<
  string,
  {
    label?: React.ReactNode
    icon?: React.ComponentType
  } & (
    | { color?: string; theme?: never }
    | { color?: never; theme: Record<keyof typeof THEMES, string> }
  )
>

type ChartContextProps = {
  config: ChartConfig
}

const ChartContext = React.createContext<ChartContextProps | null>(null)

function useChart() {
  const context = React.useContext(ChartContext)

  if (!context) {
    throw new Error("useChart must be used within a <ChartContainer />")
  }

  return context
}

function ChartContainer({
  id,
  className,
  children,
  config,
  initialDimension = INITIAL_DIMENSION,
  ...props
}: React.ComponentProps<"div"> & {
  config: ChartConfig
  children: React.ComponentProps<
    typeof RechartsPrimitive.ResponsiveContainer
  >["children"]
  initialDimension?: {
    width: number
    height: number
  }
}) {
  const uniqueId = React.useId()
  const chartId = `chart-${id ?? uniqueId.replace(/:/g, "")}`

  return (
    <ChartContext.Provider value={{ config }}>
      <div
        data-slot="chart"
        data-chart={chartId}
        className={cn(
          "flex aspect-video justify-center text-xs [&_.recharts-cartesian-axis-tick_text]:fill-muted-foreground [&_.recharts-cartesian-grid_line[stroke='#ccc']]:stroke-border/50 [&_.recharts-curve.recharts-tooltip-cursor]:stroke-border [&_.recharts-dot[stroke='#fff']]:stroke-transparent [&_.recharts-layer]:outline-hidden [&_.recharts-polar-grid_[stroke='#ccc']]:stroke-border [&_.recharts-radial-bar-background-sector]:fill-muted [&_.recharts-rectangle.recharts-tooltip-cursor]:fill-muted [&_.recharts-reference-line_[stroke='#ccc']]:stroke-border [&_.recharts-sector]:outline-hidden [&_.recharts-sector[stroke='#fff']]:stroke-transparent [&_.recharts-surface]:outline-hidden",
          className
        )}
        {...props}
      >
        <ChartStyle id={chartId} config={config} />
        <RechartsPrimitive.ResponsiveContainer
          initialDimension={initialDimension}
        >
          {children}
        </RechartsPrimitive.ResponsiveContainer>
      </div>
    </ChartContext.Provider>
  )
}

const ChartStyle = ({ id, config }: { id: string; config: ChartConfig }) => {
  const colorConfig = Object.entries(config).filter(
    ([, config]) => config.theme ?? config.color
  )

  if (!colorConfig.length) {
    return null
  }

  return (
    <style
      dangerouslySetInnerHTML={{
        __html: Object.entries(THEMES)
          .map(
            ([theme, prefix]) => `
${prefix} [data-chart=${id}] {
${colorConfig
                .map(([key, itemConfig]) => {
                  const color =
                    itemConfig.theme?.[theme as keyof typeof itemConfig.theme] ??
                    itemConfig.color
                  return color ? `  --color-${key}: ${color};` : null
                })
                .join("\n")}
}
`
          )
          .join("\n"),
      }}
    />
  )
}

const ChartTooltip = RechartsPrimitive.Tooltip

type ChartTooltipContentProps = React.ComponentProps<typeof RechartsPrimitive.Tooltip> &
  React.ComponentProps<"div"> & {
    hideLabel?: boolean
    hideIndicator?: boolean
    indicator?: "line" | "dot" | "dashed"
    nameKey?: string
    labelKey?: string
  } & Omit<
    RechartsPrimitive.DefaultTooltipContentProps<
      TooltipValueType,
      TooltipNameType
    >,
    "accessibilityLayer"
  >

type TooltipPayload = NonNullable<ChartTooltipContentProps["payload"]>

function ChartTooltipContent({
  active,
  payload,
  className,
  indicator = "dot",
  hideLabel = false,
  hideIndicator = false,
  label,
  labelFormatter,
  labelClassName,
  formatter,
  color,
  nameKey,
  labelKey,
}: ChartTooltipContentProps) {
  const { config } = useChart()

  if (!active || !payload?.length) {
    return null
  }

  const tooltipLabel = renderTooltipLabel({ config, payload, hideLabel, labelKey, label, labelFormatter, labelClassName })

  const nestLabel = payload.length === 1 && indicator !== "dot"

  return (
    <div
      className={cn(
        "grid min-w-32 items-start gap-1.5 rounded-xl border border-border/50 bg-background px-2.5 py-1.5 text-xs shadow-lg",
        className
      )}
    >
      {!nestLabel ? tooltipLabel : null}
      <div className="grid gap-1.5">
        {payload.flatMap((item, index) => renderTooltipItem({
          item, index, config, nameKey, color, indicator, hideIndicator, formatter, nestLabel, tooltipLabel,
        }))}
      </div>
    </div>
  )
}

function renderTooltipLabel({
  config,
  payload,
  hideLabel,
  labelKey,
  label,
  labelFormatter,
  labelClassName,
}: Pick<
  ChartTooltipContentProps,
  "hideLabel" | "labelKey" | "label" | "labelFormatter" | "labelClassName"
> & { config: ChartConfig; payload: TooltipPayload }) {
  let tooltipLabel: React.ReactNode = null
  if (!hideLabel) {
    const [item] = payload
    const key = `${labelKey ?? item?.dataKey ?? item?.name ?? "value"}`
    const itemConfig = getPayloadConfigFromPayload(config, item, key)
    const value = !labelKey && typeof label === "string" ? (getOwnConfig(config, label)?.label ?? label) : itemConfig?.label

    if (labelFormatter) {
      tooltipLabel = <div className={cn("font-medium", labelClassName)}>{labelFormatter(value, payload)}</div>
    } else if (value) {
      tooltipLabel = <div className={cn("font-medium", labelClassName)}>{value}</div>
    }
  }

  return tooltipLabel
}

function renderTooltipItem({
  item,
  index,
  config,
  nameKey,
  color,
  indicator,
  hideIndicator,
  formatter,
  nestLabel,
  tooltipLabel,
}: Pick<ChartTooltipContentProps, "nameKey" | "color" | "indicator" | "hideIndicator" | "formatter"> & {
  item: TooltipPayload[number]
  index: number
  config: ChartConfig
  nestLabel: boolean
  tooltipLabel: React.ReactNode
}) {
  if (item.type === "none") {
    return []
  }

  const key = `${nameKey ?? item.name ?? item.dataKey ?? "value"}`
  const itemConfig = getPayloadConfigFromPayload(config, item, key)
  const indicatorColor = color ?? item.payload?.fill ?? item.color

  return (
    <div
      key={key}
      className={cn(
        "flex w-full flex-wrap items-stretch gap-2 [&>svg]:h-2.5 [&>svg]:w-2.5 [&>svg]:text-muted-foreground",
        indicator === "dot" && "items-center",
      )}
    >
      {renderTooltipItemBody({
        item, index, itemConfig, indicatorColor, indicator, hideIndicator, formatter, nestLabel, tooltipLabel,
      })}
    </div>
  )
}

function renderTooltipItemBody({
  item,
  index,
  itemConfig,
  indicatorColor,
  indicator,
  hideIndicator,
  formatter,
  nestLabel,
  tooltipLabel,
}: {
  item: TooltipPayload[number]
  index: number
  itemConfig: ReturnType<typeof getPayloadConfigFromPayload>
  indicatorColor: string | undefined
  indicator: ChartTooltipContentProps["indicator"]
  hideIndicator: ChartTooltipContentProps["hideIndicator"]
  formatter: ChartTooltipContentProps["formatter"]
  nestLabel: boolean
  tooltipLabel: React.ReactNode
}) {
  if (formatter && item?.value !== undefined && item.name) {
    return formatter(item.value, item.name, item, index, item.payload)
  }

  return (
    <>
      {renderTooltipIndicator({ itemConfig, indicatorColor, indicator, hideIndicator, nestLabel })}
      <div
        className={cn(
          "flex flex-1 justify-between leading-none",
          nestLabel ? "items-end" : "items-center",
        )}
      >
        <div className="grid gap-1.5">
          {nestLabel ? tooltipLabel : null}
          <span className="text-muted-foreground">{itemConfig?.label ?? item.name}</span>
        </div>
        {item.value != null && (
          <span className="font-mono font-medium text-foreground tabular-nums">
            {typeof item.value === "number" ? item.value.toLocaleString() : String(item.value)}
          </span>
        )}
      </div>
    </>
  )
}

function renderTooltipIndicator({
  itemConfig,
  indicatorColor,
  indicator,
  hideIndicator,
  nestLabel,
}: {
  itemConfig: ReturnType<typeof getPayloadConfigFromPayload>
  indicatorColor: string | undefined
  indicator: ChartTooltipContentProps["indicator"]
  hideIndicator: ChartTooltipContentProps["hideIndicator"]
  nestLabel: boolean
}) {
  if (itemConfig?.icon) {
    return <itemConfig.icon />
  }

  if (hideIndicator) {
    return null
  }

  return (
    <div
      className={cn("shrink-0 rounded-[2px] border-(--color-border) bg-(--color-bg)", {
        "h-2.5 w-2.5": indicator === "dot",
        "w-1": indicator === "line",
        "w-0 border-[1.5px] border-dashed bg-transparent": indicator === "dashed",
        "my-0.5": nestLabel && indicator === "dashed",
      })}
      style={
        {
          "--color-bg": indicatorColor,
          "--color-border": indicatorColor,
        } as React.CSSProperties
      }
    />
  )
}

/**
 * A config entry by key, own properties only: keys come from datum and
 * label names, so "constructor"/"toString"/"__proto__" must miss rather
 * than resolve through Object.prototype.
 */
function getOwnConfig(config: ChartConfig, key: string) {
  return Object.hasOwn(config, key) ? config[key] : undefined
}

function getPayloadConfigFromPayload(
  config: ChartConfig,
  payload: TooltipPayload[number],
  key: string
) {
  const payloadPayload =
    "payload" in payload &&
      typeof payload.payload === "object" &&
      payload.payload !== null
      ? payload.payload
      : undefined

  let configLabelKey: string = key

  if (
    Object.hasOwn(payload, key) &&
    typeof payload[key as keyof typeof payload] === "string"
  ) {
    configLabelKey = payload[key as keyof typeof payload] as string
  } else if (
    payloadPayload &&
    Object.hasOwn(payloadPayload, key) &&
    typeof payloadPayload[key as keyof typeof payloadPayload] === "string"
  ) {
    configLabelKey = payloadPayload[
      key as keyof typeof payloadPayload
    ] as string
  }

  return getOwnConfig(config, configLabelKey) ?? getOwnConfig(config, key)
}

export {
  ChartContainer,
  ChartTooltip,
  ChartTooltipContent,
  ChartStyle,
}
