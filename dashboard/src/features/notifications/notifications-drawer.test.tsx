// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { format } from "date-fns";
import { useState, type ComponentProps, type ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { Notification } from "./types";
import { NotificationsDrawer } from "./notifications-drawer";

const state = vi.hoisted(() => ({
  notifications: [] as Notification[],
  canRead: true,
  unavailable: false,
  uncertain: false,
  markUncertain: false,
  error: null as Error | null,
  isFetchNextPageError: false,
  retryPreference: vi.fn(),
  refetch: vi.fn(),
  isLoading: false,
  markAsRead: vi.fn(),
  fetchNextPage: vi.fn(),
  isFetchingNextPage: false,
  hasNextPage: false,
}));
vi.mock("./use-notifications", () => ({ useNotifications: () => ({ ...state }) }));
vi.mock("next/link", () => ({
  default: ({
    prefetch,
    onClick,
    ...props
  }: ComponentProps<"a"> & { prefetch?: boolean }) => {
    void prefetch;
    // jsdom cannot navigate a document; suppress it so the row click still lands.
    return (
      <a
        {...props}
        onClick={(event) => {
          event.preventDefault();
          onClick?.(event);
        }}
      />
    );
  },
}));
// jsdom has no viewport geometry; render virtual rows explicitly.
vi.mock("react-virtuoso", () => ({
  Virtuoso: ({
    totalCount,
    itemContent,
    endReached,
    components,
  }: {
    totalCount: number;
    itemContent: (_index: number) => ReactNode;
    endReached: () => void;
    components: { Footer: () => ReactNode };
  }) => (
    <div>
      {Array.from({ length: totalCount }, (_, index) => (
        <div key={index} data-testid="notification-row">
          {itemContent(index)}
        </div>
      ))}
      <button onClick={endReached}>Load next page</button>
      <div data-testid="footer">
        <components.Footer />
      </div>
    </div>
  ),
}));
const close = vi.fn();
const item = (
  id: string,
  overrides: Partial<Notification> = {},
): Notification => ({
  id,
  kind: "WEB_INFO",
  payload: JSON.stringify({
    title: id,
    message: "Finished 'job' safely",
    action_url: `/jobs/${id}`,
  }),
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  ...overrides,
});
beforeEach(() => {
  vi.setSystemTime(new Date("2026-06-15T12:00:00Z"));
  vi.clearAllMocks();
  Object.assign(state, {
    notifications: [],
    canRead: true, unavailable: false, uncertain: false, markUncertain: false, error: null, isFetchNextPageError: false,
    isLoading: false,
    isFetchingNextPage: false,
    hasNextPage: false,
  });
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});
const mount = () => render(<NotificationsDrawer open onClose={close} />);

/** Find the notification row around its link. */
const rowOf = (name: RegExp) => {
  const row = screen.getByRole("link", { name }).closest("div.group");
  if (!row) throw new Error(`no row rendered for ${String(name)}`);
  return row.className;
};

/** Extract the row's severity accent. */
const severityOf = (name: RegExp) =>
  rowOf(name)
    .split(" ")
    .filter((token) => /^border-(red|orange|blue|green)-500$/.test(token));

it("renders empty and loading states and disables empty bulk reads", () => {
  const view = mount();
  expect(screen.getByText("You're all caught up!")).toBeTruthy();
  expect(
    (screen.getByRole("button", { name: "Mark as read" }) as HTMLButtonElement)
      .disabled,
  ).toBe(true);
  expect(
    screen
      .getByRole("checkbox", { name: "Select all notifications" })
      .getAttribute("aria-checked"),
  ).toBe("false");
  state.isLoading = true;
  view.rerender(<NotificationsDrawer open onClose={close} />);
  expect(screen.queryByText("You're all caught up!")).toBeNull();
  expect(document.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(30);
});
it("keeps existing rows visible while a background load runs", () => {
  state.notifications = [item("one")];
  state.isLoading = true;
  mount();
  expect(screen.getByRole("link", { name: /one/ })).toBeTruthy();
  expect(screen.queryByText("You're all caught up!")).toBeNull();
  expect(document.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(0);
});
it("groups dates and safely highlights quotes without injecting HTML", () => {
  const yesterday = new Date();
  yesterday.setDate(yesterday.getDate() - 1);
  const archived = new Date("2020-01-02T12:00:00Z");
  state.notifications = [
    item("today"),
    item("same day", { kind: "UNKNOWN" }),
    item("yesterday", {
      created_at: yesterday.toISOString(),
      kind: "WEB_WARN",
    }),
    item("old", {
      created_at: archived.toISOString(),
      kind: "WEB_ERROR",
      read_at: "2020-01-02",
      payload: JSON.stringify({
        title: "old",
        message: "<img src=x> & 'a<b & \"quoted\"' tail",
        action_url: "https://evil.example",
      }),
    }),
    item("success", { kind: "WEB_SUCCESS" }),
  ];
  mount();
  // Headings print the reader's calendar day, so derive the label the same way.
  expect(
    screen.getAllByTestId("notification-row").map((row) =>
      within(row).queryByRole("checkbox")?.getAttribute("aria-label") ?? row.textContent,
    ),
  ).toEqual([
    "Today",
    "Select today",
    "Select same day",
    "Select success",
    "Yesterday",
    "Select yesterday",
    format(archived, "MMM d, yyyy"),
    "Select old",
  ]);
  expect(screen.getByRole("link", { name: /^today/ }).getAttribute("href")).toBe(
    "/jobs/today",
  );
  const old = screen.getByRole("link", { name: /old/ });
  expect(old.getAttribute("href")).toBe("/");
  expect(old.querySelector("img")).toBeNull();
  expect(old.querySelector(".font-semibold")?.textContent).toBe(
    'a<b & "quoted"',
  );
  expect(old.textContent).toContain("<img src=x> &");
});
it("colours every kind by severity and falls back to info", () => {
  state.notifications = [
    item("error", { kind: "WEB_ERROR" }),
    item("alert", { kind: "WEB_ALERT" }),
    item("warn", { kind: "WEB_WARN" }),
    item("info", { kind: "WEB_INFO" }),
    item("success", { kind: "WEB_SUCCESS" }),
    item("unmapped", { kind: "SOMETHING_ELSE" }),
    item("prototype", { kind: "constructor" }),
  ];
  mount();
  // Assert each kind's accent to catch missing mappings.
  expect(severityOf(/^error/)).toEqual(["border-orange-500"]);
  expect(severityOf(/^alert/)).toEqual(["border-red-500"]);
  expect(severityOf(/^warn/)).toEqual(["border-red-500"]);
  expect(severityOf(/^info/)).toEqual(["border-blue-500"]);
  expect(severityOf(/^success/)).toEqual(["border-green-500"]);
  expect(severityOf(/^unmapped/)).toEqual(["border-blue-500"]);
  expect(severityOf(/^prototype/)).toEqual(["border-blue-500"]);
});
it("toggles individual and all selections and reads only visible IDs", () => {
  state.notifications = [item("one"), item("two")];
  const view = mount();
  const toggleAll = () =>
    fireEvent.click(
      screen.getByRole("checkbox", { name: "Select all notifications" }),
    );
  fireEvent.click(screen.getByRole("checkbox", { name: "Select one" }));
  expect(screen.getByText("1 selected")).toBeTruthy();
  fireEvent.click(screen.getByRole("checkbox", { name: "Select one" }));
  expect(screen.getByText("0 selected")).toBeTruthy();
  toggleAll();
  expect(screen.getByText("2 selected")).toBeTruthy();
  toggleAll();
  expect(screen.getByText("0 selected")).toBeTruthy();
  toggleAll();
  state.notifications = [item("two")];
  view.rerender(<NotificationsDrawer open onClose={close} />);
  expect(screen.getByText("1 selected")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Mark as read" }));
  expect(state.markAsRead).toHaveBeenCalledWith(["two"]);
  expect(screen.getByText("0 selected")).toBeTruthy();
});
it("reads unread links and removes only the clicked selection", () => {
  state.notifications = [
    item("unread"),
    item("read", { read_at: new Date().toISOString() }),
  ];
  mount();
  const unreadSelection = screen.getByRole("checkbox", { name: "Select unread" });
  const readSelection = screen.getByRole("checkbox", { name: "Select read" });
  fireEvent.click(readSelection);
  fireEvent.click(unreadSelection);
  expect(readSelection.getAttribute("aria-checked")).toBe("true");
  expect(unreadSelection.getAttribute("aria-checked")).toBe("true");
  fireEvent.click(screen.getByRole("link", { name: /unread/ }));
  expect(state.markAsRead).toHaveBeenCalledWith(["unread"]);
  expect(screen.getByText("1 selected")).toBeTruthy();
  expect(unreadSelection.getAttribute("aria-checked")).toBe("false");
  expect(readSelection.getAttribute("aria-checked")).toBe("true");
  fireEvent.click(screen.getByRole("link", { name: /^read/ }));
  expect(state.markAsRead).toHaveBeenCalledTimes(1);
  expect(screen.getByText("0 selected")).toBeTruthy();
  expect(readSelection.getAttribute("aria-checked")).toBe("false");
  expect(unreadSelection.getAttribute("aria-checked")).toBe("false");
  fireEvent.click(screen.getByRole("link", { name: /^read/ }));
  expect(close).toHaveBeenCalledTimes(3);
});
it("reopens without the notification selection consumed by navigation", () => {
  state.notifications = [item("one")];
  function Drawer() {
    const [open, setOpen] = useState(true);
    return <>
      <button onClick={() => setOpen(true)}>Show notifications</button>
      <NotificationsDrawer open={open} onClose={() => { close(); setOpen(false); }} />
    </>;
  }
  render(<Drawer />);
  fireEvent.click(screen.getByRole("checkbox", { name: "Select one" }));
  fireEvent.click(screen.getByRole("link", { name: /^one/ }));
  expect(state.markAsRead).toHaveBeenCalledExactlyOnceWith(["one"]);
  expect(close).toHaveBeenCalledTimes(1);
  expect(screen.queryByRole("link", { name: /^one/ })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Show notifications" }));
  expect(screen.getByRole("checkbox", { name: "Select one" }).getAttribute("aria-checked")).toBe("false");
  expect((screen.getByRole("button", { name: "Mark as read" }) as HTMLButtonElement).disabled).toBe(true);
  expect(state.markAsRead).toHaveBeenCalledTimes(1);
});
it("clears selections when closing the sheet", () => {
  state.notifications = [item("one")];
  const view = mount();
  fireEvent.click(screen.getByRole("checkbox", { name: "Select one" }));
  fireEvent.click(screen.getByRole("button", { name: "Close" }));
  expect(close).toHaveBeenCalledTimes(1);
  view.rerender(<NotificationsDrawer open={false} onClose={close} />);
  view.rerender(<NotificationsDrawer open onClose={close} />);
  expect(screen.getByText("0 selected")).toBeTruthy();
});
it("requests pages only when available and idle and shows a pending footer", () => {
  state.notifications = [item("one")];
  const view = mount();
  fireEvent.click(screen.getByRole("button", { name: "Load next page" }));
  expect(state.fetchNextPage).not.toHaveBeenCalled();
  state.hasNextPage = true;
  view.rerender(<NotificationsDrawer open onClose={close} />);
  fireEvent.click(screen.getByRole("button", { name: "Load next page" }));
  expect(state.fetchNextPage).toHaveBeenCalledTimes(1);
  state.isFetchingNextPage = true;
  view.rerender(<NotificationsDrawer open onClose={close} />);
  expect(
    screen.getByTestId("footer").querySelector('[data-slot="skeleton"]'),
  ).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Load next page" }));
  expect(state.fetchNextPage).toHaveBeenCalledTimes(1);
});

it.each([
  [{ unavailable: true }, "Notification preferences could not be checked.", "retryPreference"],
  [{ uncertain: true }, "The preference update could not be confirmed.", "retryPreference"],
  [{ markUncertain: true }, "Some read receipts could not be confirmed.", "refetch"],
  [{ error: new Error("offline") }, "Notifications could not be refreshed.", "refetch"],
] as const)("offers recovery for %j", (flags, message, action) => {
  Object.assign(state, flags)
  mount()
  expect(screen.getByRole("status").textContent).toContain(message)
  fireEvent.click(screen.getByRole("button", { name: action === "retryPreference" ? "Retry preference" : "Retry" }))
  expect(state[action]).toHaveBeenCalledOnce()
})

it.each([false, true])("keeps selected rows visible and retries the failed read (next page: %s)", (nextPage) => {
  state.notifications = [item("visible")]
  const view = mount()
  fireEvent.click(screen.getByRole("checkbox", { name: "Select visible" }))
  state.error = new Error("read failed")
  state.isFetchNextPageError = nextPage
  view.rerender(<NotificationsDrawer open onClose={close} />)
  expect(screen.getByRole("link", { name: /visible/ })).toBeTruthy()
  expect(screen.getByText("1 selected")).toBeTruthy()
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  expect(nextPage ? state.fetchNextPage : state.refetch).toHaveBeenCalledOnce()
  expect(nextPage ? state.refetch : state.fetchNextPage).not.toHaveBeenCalled()
})

it("offers separate preference and cursor recovery when both need attention", () => {
  Object.assign(state, { uncertain: true, error: new Error("page failed"), isFetchNextPageError: true })
  mount()
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  expect(state.fetchNextPage).toHaveBeenCalledOnce()
  expect(state.retryPreference).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole("button", { name: "Retry preference" }))
  expect(state.retryPreference).toHaveBeenCalledOnce()
})

it("keeps the receipt warning without offering a disabled list retry", () => {
  Object.assign(state, { markUncertain: true, canRead: false })
  mount()
  expect(screen.getByRole("status").textContent).toContain("Some read receipts could not be confirmed.")
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull()
})
