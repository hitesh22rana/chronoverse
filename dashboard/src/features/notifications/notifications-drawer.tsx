import { useState } from "react";
import Link from "next/link";
import {
    formatDistanceToNow,
    isToday,
    isYesterday,
    format,
} from "date-fns";
import {
    Bell,
    Check,
} from "lucide-react";

import {
    Virtuoso,
    Components
} from "react-virtuoso"

import {
    Sheet,
    SheetContent,
    SheetHeader,
    SheetTitle,
} from "@/components/ui/sheet"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Skeleton } from "@/components/ui/skeleton"

import {
    useNotifications,
} from "@/features/notifications/use-notifications"
import { safeActionUrl } from "@/features/notifications/notification-data"
import type { Notification, NotificationPayload } from "@/features/notifications/types"

import { cn } from "@/lib/utils"

type Severity = "ERROR" | "ALERT" | "INFO" | "SUCCESS"

// A Map: kind comes from the payload, and a plain object would resolve
// "constructor" and friends through the prototype chain.
const KIND_TO_SEVERITY = new Map<string, Severity>([
    ["WEB_ERROR", "ERROR"],
    ["WEB_ALERT", "ALERT"],
    ["WEB_WARN", "ALERT"],
    ["WEB_INFO", "INFO"],
    ["WEB_SUCCESS", "SUCCESS"],
])

const SEVERITY_META: Record<Severity, { color: string }> = {
    ALERT: {
        color:
            "border-l-4 border-red-500 bg-red-500/5 dark:bg-red-900/20 dark:text-red-100 text-red-900",
    },
    ERROR: {
        color:
            "border-l-4 border-orange-500 bg-orange-500/5 dark:bg-orange-900/20 dark:text-orange-100 text-orange-900",
    },
    INFO: {
        color:
            "border-l-4 border-blue-500 bg-blue-500/5 dark:bg-blue-900/20 dark:text-blue-100 text-blue-900",
    },
    SUCCESS: {
        color:
            "border-l-4 border-green-500 bg-green-500/5 dark:bg-green-900/20 dark:text-green-100 text-green-900",
    },
}

function dateHeading(iso: string) {
    const d = new Date(iso)
    if (isToday(d)) return "Today"
    if (isYesterday(d)) return "Yesterday"
    return format(d, "MMM d, yyyy")
}

function escapeHtml(text: string): string {
    return text
        .replace(/&/g, "&amp;")
        .replace(/</g, "&lt;")
        .replace(/>/g, "&gt;")
        .replace(/"/g, "&quot;");
}

function highlightNotification(message: string): string {
    let result = "";
    let lastIndex = 0;
    const regex = /'([^']+)'/g;
    let match: RegExpExecArray | null;
    while ((match = regex.exec(message)) !== null) {
        const before = message.slice(lastIndex, match.index);
        result += escapeHtml(before);
        const quoted = match[1];
        result += `<span class="font-semibold">${escapeHtml(quoted)}</span>`;
        lastIndex = match.index + match[0].length;
    }
    result += escapeHtml(message.slice(lastIndex));
    return result;
}

interface NotificationsDrawerProps {
    open: boolean
    onClose: () => void
}

type FlatRow =
    | { type: "heading"; heading: string }
    | { type: "item"; n: Notification }

export function NotificationsDrawer({ open, onClose }: NotificationsDrawerProps) {
    const view = useNotifications({ preservePageError: open })
    return <NotificationView key={view.revision} open={open} onClose={onClose} view={view} />
}

function NotificationRecovery({ view }: { view: ReturnType<typeof useNotifications> }) {
    const { unavailable, uncertain, markUncertain, error, retryPreference, refetch } = view

    return (
        <>
            {(unavailable || uncertain) && (
                <RecoveryNotice
                    message={unavailable ? "Notification preferences could not be checked." : "The preference update could not be confirmed."}
                    label="Retry preference"
                    retry={retryPreference}
                />
            )}
            {(markUncertain || error) && (
                <RecoveryNotice
                    message={markUncertain ? "Some read receipts could not be confirmed." : "Notifications could not be refreshed."}
                    label="Retry"
                    retry={listRecoveryAction(view.isFetchNextPageError ? view.fetchNextPage : refetch, view.canRead)}
                />
            )}
        </>
    )
}

function listRecoveryAction(retry: () => unknown, canRead: boolean) {
    return canRead ? retry : undefined
}

function RecoveryNotice({ message, label, retry }: { message: string; label: string; retry?: () => unknown }) {
    return (
        <div role="status" className="px-4 py-2">
            <p>{message}</p>
            {retry && <Button variant="outline" size="sm" onClick={() => { void retry() }}>{label}</Button>}
        </div>
    )
}

function NotificationView({ open, onClose, view }: NotificationsDrawerProps & { view: ReturnType<typeof useNotifications> }) {
    const {
        notifications,
        isLoading,
        markAsRead,
        fetchNextPage,
        isFetchingNextPage,
        hasNextPage,
    } = view

    const flat = groupNotificationRows(notifications)

    const [selected, setSelected] = useState<Set<string>>(new Set())
    const notificationIds = new Set(notifications.map((notification) => notification.id))
    const visibleSelected = new Set([...selected].filter((id) => notificationIds.has(id)))
    const selectAll = notifications.length > 0 && notifications.every((notification) => visibleSelected.has(notification.id))

    const toggleSelect = (id: string) => {
        setSelected((prev) => {
            const next = new Set(prev)

            if (next.has(id)) {
                next.delete(id)
            } else {
                next.add(id)
            }
            return next
        })
    }

    const handleSelectAll = () => {
        if (selectAll) {
            setSelected(new Set())
        } else {
            const allIds = new Set(notifications.map((n) => n.id))
            setSelected(allIds)
        }
    }

    const clearSelection = () => {
        setSelected(new Set())
    }

    // The drawer is controlled and has no trigger, so Radix only reports dismissals here.
    const handleOpenChange = () => {
        clearSelection()
        onClose()
    }

    const bulkRead = () => {
        // The trigger is disabled while the selection is empty.
        markAsRead(Array.from(visibleSelected))
        clearSelection()
    }

    const handleNotificationClick = (notification: Notification) => {
        if (!notification.read_at) {
            markAsRead([notification.id])
        }

        setSelected((prev) => {
            if (!prev.has(notification.id)) return prev

            const next = new Set(prev)
            next.delete(notification.id)
            return next
        })
        onClose()
    }

    const renderRow = (index: number) => {
        const d = flat[index]

        if (d.type === "heading") {
            return (
                <div className="sticky bg-background text-sm font-semibold border-b px-4 py-2">
                    {d.heading}
                </div>
            )
        }

        const n = d.n
        const payload: NotificationPayload = JSON.parse(n.payload)
        const sev = KIND_TO_SEVERITY.get(n.kind) ?? "INFO"
        const meta = SEVERITY_META[sev]

        return (
            <div
                className={cn(
                    "relative px-2 py-4 flex gap-3 group hover:bg-muted/30 transition-colors cursor-pointer",
                    meta.color,
                    !n.read_at && "ring-1 ring-white/5"
                )}
            >
                <Checkbox
                    checked={visibleSelected.has(n.id)}
                    onCheckedChange={() => toggleSelect(n.id)}
                    aria-label={`Select ${payload.title}`}
                />

                <Link
                    href={safeActionUrl(payload.action_url)}
                    prefetch={false}
                    className="flex-1 min-w-0 flex flex-col gap-2"
                    onClick={() => handleNotificationClick(n)}
                >
                    <div className="flex items-center justify-between gap-2">
                        <p className="font-medium text-sm truncate">{payload.title}</p>
                        <span className="text-xs text-muted-foreground shrink-0">
                            {formatDistanceToNow(new Date(n.created_at), { addSuffix: true })}
                        </span>
                    </div>

                    <p
                        className="text-xs font-medium text-muted-foreground line-clamp-2"
                        dangerouslySetInnerHTML={{ __html: highlightNotification(payload.message) }}
                    />
                </Link>
            </div>
        )
    }

    const handleEndReached = () => {
        if (hasNextPage && !isFetchingNextPage) {
            fetchNextPage()
        }
    }

    const virtuosoComponents: Components = {
        Footer: () =>
            isFetchingNextPage ? (
                <div className="flex items-center justify-center py-3">
                    <Skeleton className="h-4 w-24" />
                </div>
            ) : null,
    }

    return (
        <Sheet open={open} onOpenChange={handleOpenChange}>
            <SheetContent className="w-full sm:max-w-md p-0 gap-0 h-full flex flex-col">
                <SheetHeader className="px-6 py-4 border-b shrink-0">
                    <div className="flex items-center gap-2">
                        <Bell className="h-5 w-5" />
                        <SheetTitle>Notifications</SheetTitle>
                    </div>
                </SheetHeader>

                <NotificationRecovery view={view} />

                <div className="px-4 py-2 border-b flex items-center justify-between gap-3 bg-background/95">
                    <div className="flex items-center gap-3">
                        <Checkbox
                            checked={selectAll}
                            onCheckedChange={handleSelectAll}
                            aria-label="Select all notifications"
                        />
                        <p className="text-sm font-medium">{visibleSelected.size || 0} selected</p>
                    </div>
                    <Button
                        size="sm"
                        variant="ghost"
                        className="gap-1 cursor-pointer"
                        onClick={bulkRead}
                        disabled={!visibleSelected.size}
                    >
                        <Check className="h-4 w-4" /> Mark as read
                    </Button>
                </div>

                <div className="flex-1 relative">
                    {isLoading && notifications.length === 0 ? (
                        [...Array(10)].map((_, i) => (
                            <div key={i} className="px-6 py-4 space-y-3">
                                <Skeleton className="h-4 w-3/4" />
                                <Skeleton className="h-3 w-full" />
                                <Skeleton className="h-3 w-1/2" />
                            </div>
                        ))
                    ) : view.unavailable || (view.error && notifications.length === 0) ? null : notifications.length === 0 ? (
                        <div className="flex flex-col items-center justify-center p-8 text-center gap-2 text-muted-foreground">
                            <Bell className="h-8 w-8" />
                            <p className="font-medium">You&apos;re all caught up!</p>
                            <p className="text-sm">We&apos;ll notify you when there&apos;s new activity.</p>
                        </div>
                    ) : (
                        <div className="h-full">
                            <Virtuoso
                                style={{ height: "100%", width: "100%" }}
                                totalCount={flat.length}
                                itemContent={renderRow}
                                endReached={handleEndReached}
                                overscan={250}
                                components={virtuosoComponents}
                            />
                        </div>
                    )}
                </div>
            </SheetContent>
        </Sheet>
    )
}

function groupNotificationRows(notifications: Notification[]): FlatRow[] {
    if (notifications.length === 0) return []
    const groups = new Map<string, Notification[]>()

    for (const n of notifications) {
        const key = dateHeading(n.created_at)
        const arr = groups.get(key) ?? []
        arr.push(n)
        groups.set(key, arr)
    }

    const result: FlatRow[] = []
    for (const [heading, arr] of groups.entries()) {
        result.push({ type: "heading", heading })
        for (const n of arr) result.push({ type: "item", n })
    }
    return result
}
