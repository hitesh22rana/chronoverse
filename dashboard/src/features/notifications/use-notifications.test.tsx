// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { queryKeys } from "@/lib/api/query-keys";
import { queryRefetchIntervals } from "@/lib/api/query-policy";
import type { User } from "@/features/users/types";
import { useNotifications } from "./use-notifications";

const mocks = vi.hoisted(() => ({
  user: undefined as User | undefined,
  fetchApi: vi.fn(),
  fetchApiJson: vi.fn(),
  error: vi.fn(),
}));
vi.mock("@/features/users/use-users", () => ({
  useUsers: () => ({ user: mocks.user }),
}));
vi.mock("@/lib/api/client", () => ({
  fetchApi: mocks.fetchApi,
  fetchApiJson: mocks.fetchApiJson,
}));
vi.mock("sonner", () => ({ toast: { error: mocks.error } }));
const clients: QueryClient[] = [];
const notification = (id: string) => ({
  id,
  kind: "WEB_INFO",
  payload: "{}",
  created_at: "2026-01-01",
  updated_at: "2026-01-01",
});
function mount(options?: { poll?: boolean }) {
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
      mutations: { retry: false },
    },
  });
  clients.push(client);
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  return {
    ...renderHook(() => useNotifications(options), { wrapper }),
    client,
  };
}
beforeEach(() => {
  vi.clearAllMocks();
  mocks.fetchApi.mockReset();
  mocks.fetchApiJson.mockReset();
  mocks.user = {
    email: "user@example.com",
    notification_preference: "ALL",
    created_at: "",
    updated_at: "",
  };
  mocks.fetchApi.mockResolvedValue(undefined);
  mocks.fetchApiJson.mockResolvedValue({ notifications: [] });
});
afterEach(() => {
  cleanup();
  clients.splice(0).forEach((client) => client.clear());
});

it("fetches and flattens cursor pages, preserving their order", async () => {
  mocks.fetchApiJson
    .mockResolvedValueOnce({
      notifications: [notification("first")],
      cursor: "a & b",
    })
    .mockResolvedValueOnce({ notifications: [notification("second")] });
  const { result } = mount();
  await waitFor(() =>
    expect(result.current.notifications.map((item) => item.id)).toEqual([
      "first",
    ]),
  );
  expect(result.current.hasNextPage).toBe(true);
  await act(async () => {
    await result.current.fetchNextPage();
  });
  await waitFor(() =>
    expect(result.current.notifications.map((item) => item.id)).toEqual([
      "first",
      "second",
    ]),
  );
  expect(mocks.fetchApiJson.mock.calls[0][0]).not.toContain("cursor");
  expect(mocks.fetchApiJson.mock.calls[1][0]).toContain("cursor=a+%26+b");
  expect(result.current.hasNextPage).toBe(false);
});

it.each([undefined, "NONE"])(
  "does not fetch for an unavailable or opted-out user (%s)",
  async (preference) => {
    mocks.user = preference
      ? { ...mocks.user!, notification_preference: preference as "NONE" }
      : undefined;
    const { result, client } = mount();
    expect(result.current.notifications).toEqual([]);
    expect(result.current.isLoading).toBe(false);
    expect(mocks.fetchApiJson).not.toHaveBeenCalled();
    // Polling is opt-in; the default hook must leave the interval off.
    expect(
      client.getQueryCache().findAll({ queryKey: queryKeys.notifications })[0]?.options,
    ).toMatchObject({ refetchInterval: false });
  },
);

it("configures optional foreground polling and exposes refetch", async () => {
  const { result, client } = mount({ poll: true });
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(1));
  const options = client
    .getQueryCache()
    .findAll({ queryKey: queryKeys.notifications })[0]!.options;
  expect(options).toMatchObject({
    refetchInterval: queryRefetchIntervals.notifications,
    refetchIntervalInBackground: false,
  });
  await act(async () => {
    await result.current.refetch();
  });
  expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2);
});

it("polls the list once per configured interval, and not at all without polling", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  try {
    const reads = () => mocks.fetchApiJson.mock.calls.length;
    const idle = mount();
    await waitFor(() => expect(reads()).toBe(1));

    await act(async () => {
      await vi.advanceTimersByTimeAsync(queryRefetchIntervals.notifications * 2);
    });
    expect(reads()).toBe(1);
    idle.unmount();

    const polling = mount({ poll: true });
    await waitFor(() => expect(reads()).toBe(2));

    // Verify the configured interval actually refetches.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(queryRefetchIntervals.notifications);
    });
    expect(reads()).toBe(3);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(queryRefetchIntervals.notifications);
    });
    expect(reads()).toBe(4);

    polling.unmount();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(queryRefetchIntervals.notifications * 2);
    });
    expect(reads()).toBe(4);
  } finally {
    vi.useRealTimers();
  }
});

it("surfaces fetch failures without inventing notifications", async () => {
  mocks.fetchApiJson.mockRejectedValue(new Error("offline"));
  const { result } = mount();
  await waitFor(() => expect(result.current.error?.message).toBe("offline"));
  expect(result.current.notifications).toEqual([]);
});

it("cancels a pending cursor read and starts at page one after marking read", async () => {
  let finishOldPage!: (_page: unknown) => void
  mocks.fetchApiJson
    .mockResolvedValueOnce({ notifications: [notification("read")], cursor: "next" })
    .mockImplementationOnce(() => new Promise((resolve) => { finishOldPage = resolve }))
    .mockResolvedValueOnce({ notifications: [notification("fresh")] })
  const { result } = mount()
  await waitFor(() => expect(result.current.hasNextPage).toBe(true))
  act(() => { void result.current.fetchNextPage() })
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2))
  const oldSignal = mocks.fetchApiJson.mock.calls[1][2]?.signal as AbortSignal | undefined
  const ids = Array.from({ length: 101 }, (_, index) => String(index))
  act(() => result.current.markAsRead(ids))
  await waitFor(() => expect(result.current.notifications.map((row) => row.id)).toEqual(["fresh"]))
  expect(oldSignal?.aborted).toBe(true)
  expect(mocks.fetchApiJson.mock.calls[2][0]).not.toContain("cursor")
  expect(mocks.fetchApi.mock.calls.map((call) => JSON.parse(call[2].body).ids.length)).toEqual([100, 1])
  await act(async () => finishOldPage({ notifications: [notification("obsolete")] }))
  expect(result.current.notifications.map((row) => row.id)).toEqual(["fresh"])
})

it("does not dispatch mark-read while notifications are unavailable", async () => {
  mocks.user = undefined
  const { result } = mount()
  await act(async () => result.current.markAsRead(["absent"]))
  expect(mocks.fetchApi).not.toHaveBeenCalled()
})

it("rechecks an ambiguous preference write even when notifications are disabled", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const { useUsers } = await vi.importActual<typeof import("@/features/users/use-users")>("@/features/users/use-users")
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  clients.push(client)
  const user = { ...mocks.user!, notification_preference: "NONE" }
  mocks.fetchApiJson.mockResolvedValueOnce(user).mockRejectedValueOnce(new Error("offline"))
    .mockResolvedValueOnce({ ...user, notification_preference: "ALL" })
  mocks.fetchApi.mockImplementationOnce(async (_, __, options) => {
    options.beforeDispatch()
    throw new Error("lost response")
  })
  const { result } = renderHook(() => useUsers(), {
    wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  })
  try {
    await waitFor(() => expect(result.current.user?.notification_preference).toBe("NONE"))
    act(() => result.current.updateUser({ notification_preference: "ALL" }))
    await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2))
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
    await waitFor(() => expect(result.current.user?.notification_preference).toBe("ALL"))
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(3)
  } finally {
    vi.useRealTimers()
  }
})
