// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { queryKeys } from "@/lib/api/query-keys";
import { queryRefetchIntervals } from "@/lib/api/query-policy";
import type { User } from "@/features/users/types";
import { notificationStore } from "./notification-reconciliation";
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
vi.mock("sonner", () => ({ toast: { error: mocks.error, success: vi.fn() } }));
const clients: QueryClient[] = [];
const notification = (id: string) => ({
  id,
  kind: "WEB_INFO",
  payload: "{}",
  created_at: "2026-01-01",
  updated_at: "2026-01-01",
});
function mount(options?: { poll?: boolean; preservePageError?: boolean }) {
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
      mutations: { retry: false },
    },
  });
  clients.push(client);
  if (mocks.user) notificationStore(client).observe(mocks.user);
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  return {
    ...renderHook((options) => useNotifications(options), { wrapper, initialProps: options }),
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
    refetchInterval: expect.any(Function),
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

it.each([false, true])("rechecks an ambiguous preference write with notifications disabled (early retry: %s)", async (earlyRetry) => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const { useUsers } = await vi.importActual<typeof import("@/features/users/use-users")>("@/features/users/use-users")
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  clients.push(client)
  const user = { ...mocks.user!, notification_preference: "NONE" }
  mocks.fetchApiJson.mockResolvedValueOnce(user).mockRejectedValueOnce(new Error("offline"))
  if (earlyRetry) mocks.fetchApiJson.mockResolvedValueOnce(user)
  mocks.fetchApiJson.mockResolvedValueOnce({ ...user, notification_preference: "ALL" })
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
    await waitFor(() => expect(result.current.isUpdating).toBe(false))
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2)
    if (earlyRetry) await act(async () => notificationStore(client).retry())
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
    await waitFor(() => expect(result.current.user?.notification_preference).toBe("ALL"))
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(earlyRetry ? 4 : 3)
    expect(notificationStore(client).snapshot().uncertain).toBe(false)
  } finally {
    vi.useRealTimers()
  }
})

it.each(["NONE", "ALERTS"] as const)("retires the old cursor chain when User reports %s", async (preference) => {
  mocks.fetchApiJson
    .mockResolvedValueOnce({ notifications: [notification("old")], cursor: "next" })
    .mockImplementationOnce(() => new Promise(() => {}))
    .mockResolvedValue({ notifications: [notification("fresh")] })
  const { result, client } = mount()
  await waitFor(() => expect(result.current.hasNextPage).toBe(true))
  act(() => { void result.current.fetchNextPage() })
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2))
  const signal = mocks.fetchApiJson.mock.calls[1][2].signal as AbortSignal
  act(() => notificationStore(client).observe({ ...mocks.user!, notification_preference: preference }))
  if (preference === "ALERTS") {
    await waitFor(() => expect(result.current.notifications.map((row) => row.id)).toEqual(["fresh"]))
    expect(mocks.fetchApiJson.mock.calls[2][0]).not.toContain("cursor")
  } else {
    expect(result.current.notifications).toEqual([])
  }
  expect(signal.aborted).toBe(true)
  expect(mocks.fetchApiJson).toHaveBeenCalledTimes(preference === "ALERTS" ? 3 : 2)
})

it("rejects dispatch once the elapsed budget passes even before the abort timer fires", async () => {
  const { useUsers } = await vi.importActual<typeof import("@/features/users/use-users")>("@/features/users/use-users")
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  clients.push(client)
  mocks.fetchApiJson.mockResolvedValue(mocks.user)
  const dispatched = vi.fn()
  const clock = vi.spyOn(performance, "now").mockReturnValue(0)
  mocks.fetchApi.mockImplementationOnce(async (_url, _message, options) => {
    clock.mockReturnValue(10_001)
    expect(options.signal.aborted).toBe(false)
    options.beforeDispatch()
    dispatched()
  })
  try {
    const { result } = renderHook(() => useUsers(), {
      wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
    })
    await waitFor(() => expect(result.current.user?.email).toBe(mocks.user?.email))
    act(() => result.current.updateUser({ notification_preference: "ALERTS" }))
    await waitFor(() => expect(result.current.updateError?.name).toBe("TimeoutError"))
    expect(dispatched).not.toHaveBeenCalled()
    expect(notificationStore(client).snapshot().uncertain).toBe(false)
  } finally {
    clock.mockRestore()
  }
})

it.each([false, true])("only repairs a retired view for the same account (replacement: %s)", async (replaced) => {
  mocks.fetchApiJson.mockResolvedValue({ notifications: [notification("unread")] })
  let loseResponse!: () => void
  mocks.fetchApi.mockImplementationOnce(async (_url, _message, options) => {
    options.beforeDispatch()
    await new Promise((_resolve, reject) => {
      loseResponse = () => reject(new Error("lost response"))
    })
  })
  const { result, client } = mount()
  await waitFor(() => expect(result.current.notifications).toHaveLength(1))
  act(() => result.current.markAsRead(["unread"]))
  await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledOnce())
  act(() => notificationStore(client).observe({
    ...mocks.user!,
    email: replaced ? "replacement@example.com" : mocks.user!.email,
    notification_preference: "ALERTS",
  }))
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2))
  await act(async () => loseResponse())
  if (!replaced) await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(3))
  else expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2)
  expect(result.current.markUncertain).toBe(!replaced)
  act(() => notificationStore(client).reset())
})

it.each([1, 101])("repairs a dispatched timeout when marking %i notifications read", async (count) => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  mocks.fetchApiJson.mockResolvedValue({ notifications: [notification("unread")] })
  mocks.fetchApi.mockImplementationOnce(async (_url, _message, options) => {
    options.beforeDispatch()
    await new Promise((_resolve, reject) => {
      options.signal.addEventListener("abort", () => reject(options.signal.reason), { once: true })
    })
  })
  const { result, client } = mount()
  try {
    await waitFor(() => expect(result.current.notifications).toHaveLength(1))
    act(() => result.current.markAsRead(Array.from({ length: count }, (_, i) => String(i))))
    await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(Math.ceil(count / 100)))
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
    await waitFor(() => expect(result.current.markUncertain).toBe(true))
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2)
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
    expect(result.current.markUncertain).toBe(false)
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(3)
  } finally {
    act(() => notificationStore(client).reset())
    vi.useRealTimers()
  }
})

it("rejects a reconciliation response received after the deadline before the abort timer fires", async () => {
  const { result, client } = mount()
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledOnce())
  const clock = vi.spyOn(performance, "now").mockReturnValue(0)
  mocks.fetchApiJson.mockImplementationOnce(async (_url, _message, options) => {
    clock.mockReturnValue(10_001)
    expect(options.signal.aborted).toBe(false)
    return { ...mocks.user!, notification_preference: "NONE" }
  })
  try {
    await act(async () => { await result.current.retryPreference() })
    expect(result.current.unavailable).toBe(true)
    expect(client.getQueryData(queryKeys.user)).toBeUndefined()
  } finally {
    clock.mockRestore()
  }
})

it.each([[400, false], [408, true], [503, true]] as const)(
  "distinguishes a rejected mark-read response %i from an unknown outcome",
  async (status, unknown) => {
    mocks.fetchApiJson.mockResolvedValue({ notifications: [notification("unread")] })
    mocks.fetchApi.mockImplementationOnce(async (_url, _message, options) => {
      options.beforeDispatch()
      throw Object.assign(new Error("mark-read failed"), { status })
    })
    const { result, client } = mount()
    await waitFor(() => expect(result.current.notifications).toHaveLength(1))
    act(() => result.current.markAsRead(["unread"]))
    await waitFor(() => expect(mocks.error).toHaveBeenCalledOnce())
    expect(result.current.markUncertain).toBe(unknown)
    expect(mocks.error.mock.calls[0][0]).toContain(unknown ? "may have been marked" : "Could not mark")
    act(() => notificationStore(client).reset())
  },
)

it("rejects stale pagination, refresh, and writes once recovery starts", async () => {
  mocks.fetchApiJson.mockResolvedValue({ notifications: [notification("unread")], cursor: "next" })
  const { result, client } = mount()
  await waitFor(() => expect(result.current.hasNextPage).toBe(true))
  let resume!: () => void
  mocks.fetchApi.mockImplementationOnce(async (_url, _message, options) => {
    await new Promise<void>((resolve) => { resume = resolve })
    options.beforeDispatch()
  })
  const old = result.current
  act(() => old.markAsRead(["unread"]))
  await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledOnce())
  mocks.fetchApiJson.mockImplementationOnce(() => new Promise(() => {}))
  act(() => { void old.retryPreference() })
  await act(async () => {
    resume()
    await old.refetch()
    await old.fetchNextPage()
    old.markAsRead(["unread"])
  })
  expect(mocks.fetchApi).toHaveBeenCalledOnce()
  expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2)
  act(() => notificationStore(client).reset())
})

it("joins manual checks and ignores a late User response after session reset", async () => {
  const { result, client } = mount()
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledOnce())
  const held = Promise.withResolvers<User>()
  mocks.fetchApiJson.mockReturnValueOnce(held.promise)
  act(() => {
    void result.current.retryPreference()
    void result.current.retryPreference()
  })
  expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2)
  const signal = mocks.fetchApiJson.mock.calls[1][2].signal as AbortSignal
  act(() => notificationStore(client).reset())
  await act(async () => held.resolve(mocks.user!))
  expect(signal.aborted).toBe(true)
  expect(client.getQueryData(queryKeys.user)).toBeUndefined()
  expect(result.current.notifications).toEqual([])
})

it("recovers an unavailable list when the next authoritative User read succeeds", async () => {
  const { result, client } = mount()
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledOnce())
  mocks.fetchApiJson.mockResolvedValueOnce(null)
  await act(async () => { await result.current.retryPreference() })
  expect(result.current.unavailable).toBe(true)
  mocks.fetchApiJson.mockResolvedValueOnce({ notifications: [notification("fresh")] })
  act(() => notificationStore(client).observe(mocks.user!))
  await waitFor(() => expect(result.current.notifications.map((row) => row.id)).toEqual(["fresh"]))
})

it.each([false, true])("suppresses stale preference callbacks and settlement feedback (reject: %s)", async (reject) => {
  const { useUsers } = await vi.importActual<typeof import("@/features/users/use-users")>("@/features/users/use-users")
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  clients.push(client)
  const response = Promise.withResolvers<void>()
  mocks.fetchApiJson.mockResolvedValue(mocks.user)
  mocks.fetchApi.mockReturnValueOnce(response.promise)
  const { result } = renderHook(() => useUsers(), {
    wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  })
  await waitFor(() => expect(result.current.user?.email).toBe(mocks.user?.email))
  const submit = result.current.updateUser
  const applied = vi.fn()
  act(() => submit({ notification_preference: "ALERTS" }, applied))
  await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledOnce())
  act(() => {
    notificationStore(client).reset()
    submit({ notification_preference: "NONE" }, applied)
  })
  await act(async () => {
    if (reject) response.reject(new Error("response lost"))
    else response.resolve()
  })
  expect(mocks.fetchApi).toHaveBeenCalledOnce()
  expect(applied).not.toHaveBeenCalled()
  expect(mocks.error).not.toHaveBeenCalled()
})

it("keeps a preference write exclusive and leaves a retired reconciliation silent", async () => {
  const { result, client } = mount()
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledOnce())
  const store = notificationStore(client)
  const session = store.snapshot().session
  const write = Promise.withResolvers<void>()
  let first!: Promise<boolean>
  act(() => { first = store.preference(session, "ALERTS", () => write.promise) })
  expect(result.current.retryPreference()).toBeUndefined()
  const otherWrite = vi.fn()
  await expect(store.preference(session, "NONE", otherWrite)).resolves.toBe(false)
  expect(otherWrite).not.toHaveBeenCalled()

  const read = Promise.withResolvers<User>()
  mocks.fetchApiJson.mockReturnValueOnce(read.promise)
  await act(async () => write.resolve())
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2))
  act(() => store.reset())
  await act(async () => {
    read.reject(new Error("retired read failed"))
    await first
    store.markSettled(session, true)
  })
  expect(result.current.unavailable).toBe(false)
  expect(result.current.markUncertain).toBe(false)
  expect(client.getQueryData(queryKeys.user)).toBeUndefined()
})

it("loads the next cursor even while the current page is refreshing", async () => {
  const poll = Promise.withResolvers<unknown>()
  mocks.fetchApiJson.mockResolvedValueOnce({ notifications: [notification("one")], cursor: "next" })
    .mockReturnValueOnce(poll.promise)
    .mockResolvedValueOnce({ notifications: [notification("two")] })
  const { result } = mount()
  await waitFor(() => expect(result.current.hasNextPage).toBe(true))
  act(() => { void result.current.refetch() })
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2))
  await act(async () => {
    const nextPage = result.current.fetchNextPage()
    poll.resolve({ notifications: [notification("one")], cursor: "next" })
    await nextPage
  })
  expect(mocks.fetchApiJson.mock.calls[2]?.[0]).toContain("cursor=next")
  await waitFor(() => expect(result.current.notifications.map((row) => row.id)).toEqual(["one", "two"]))
})

it.each([true, false])("reports a rejected or skipped mark-read after a list reset (dispatched: %s)", async (dispatched) => {
  mocks.fetchApiJson.mockResolvedValue({ notifications: [notification("unread")] })
  const writes = [Promise.withResolvers<void>(), Promise.withResolvers<void>()]
  for (const write of writes) mocks.fetchApi.mockImplementationOnce(async (_url, _message, options) => {
    if (dispatched || write === writes[0]) options.beforeDispatch()
    await write.promise
    if (!dispatched && write === writes[1]) options.beforeDispatch()
  })
  const { result } = mount()
  await waitFor(() => expect(result.current.notifications).toHaveLength(1))
  act(() => {
    result.current.markAsRead(["first"])
    result.current.markAsRead(["second"])
  })
  await waitFor(() => expect(mocks.fetchApi).toHaveBeenCalledTimes(2))
  await act(async () => writes[0].resolve())
  await waitFor(() => expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2))
  await act(async () => {
    if (dispatched) writes[1].reject(Object.assign(new Error("rejected"), { status: 400 }))
    else writes[1].resolve()
  })
  await waitFor(() => expect(mocks.error).toHaveBeenCalledWith("Could not mark all selected notifications as read."))
})

it.each(["retry", "close"] as const)("preserves a failed cursor while open, then resumes polling on %s", async (action) => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const firstPage = { notifications: [notification("one")], cursor: "next" }
  mocks.fetchApiJson.mockResolvedValueOnce(firstPage)
    .mockRejectedValueOnce(new Error("page failed"))
    .mockImplementation(async (url: string) => url.includes("cursor=next")
      ? { notifications: [notification("two")] }
      : firstPage)
  const { result, rerender } = mount({ poll: true, preservePageError: true })
  try {
    await waitFor(() => expect(result.current.hasNextPage).toBe(true))
    await act(async () => { await result.current.fetchNextPage() })
    await waitFor(() => expect(result.current.isFetchNextPageError).toBe(true))
    await act(async () => { await vi.advanceTimersByTimeAsync(queryRefetchIntervals.notifications) })
    expect(result.current.isFetchNextPageError).toBe(true)
    expect(mocks.fetchApiJson).toHaveBeenCalledTimes(2)
    if (action === "close") {
      mocks.fetchApiJson.mockResolvedValueOnce({ notifications: [notification("new")] })
      rerender({ poll: true, preservePageError: false })
      await act(async () => { await vi.advanceTimersByTimeAsync(queryRefetchIntervals.notifications) })
      await waitFor(() => expect(result.current.notifications.map((row) => row.id)).toEqual(["new"]))
      return
    }
    await act(async () => { await result.current.fetchNextPage() })
    await waitFor(() => expect(result.current.notifications.map((row) => row.id)).toEqual(["one", "two"]))
    expect(mocks.fetchApiJson.mock.calls[2]?.[0]).toContain("cursor=next")
    await act(async () => { await vi.advanceTimersByTimeAsync(queryRefetchIntervals.notifications) })
    expect(mocks.fetchApiJson.mock.calls.length).toBeGreaterThan(3)
  } finally {
    vi.useRealTimers()
  }
})

it.each([false, true])("keeps older preference recovery after verifying the newer write (lost response: %s)", async (lostResponse) => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const { result, client } = mount()
  const store = notificationStore(client)
  const session = store.snapshot().session
  const original = mocks.user!
  try {
    await waitFor(() => expect(result.current.error).toBeNull())
    mocks.fetchApiJson.mockResolvedValueOnce(original)
    await act(async () => {
      await expect(store.preference(session, "NONE", async (_signal, dispatch) => {
        dispatch()
        throw new Error("response lost")
      })).rejects.toThrow("response lost")
    })
    if (lostResponse) {
      mocks.fetchApiJson.mockResolvedValueOnce(original)
      await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
      expect(store.snapshot().uncertain).toBe(true)
    }
    mocks.fetchApiJson.mockResolvedValueOnce({ ...original, notification_preference: "ALERTS" })
    await act(async () => {
      await expect(store.preference(session, "ALERTS", async (_signal, dispatch) => {
        dispatch()
        if (lostResponse) throw new Error("second response lost")
      })).resolves.toBe(true)
    })
    expect(store.snapshot().user?.notification_preference).toBe("ALERTS")
    expect(store.snapshot().uncertain).toBe(true)
    mocks.fetchApiJson.mockImplementation(async (url: string) => url.endsWith("/users")
      ? { ...original, notification_preference: "NONE" }
      : { notifications: [] })
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
    expect(store.snapshot().user?.notification_preference).toBe("NONE")
    expect(store.snapshot().uncertain).toBe(false)
  } finally {
    act(() => store.reset())
    vi.useRealTimers()
  }
})

it("keeps the older write unresolved when a newer write saves the same value", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const { client } = mount()
  const store = notificationStore(client)
  const session = store.snapshot().session
  const original = mocks.user!
  let saved: User["notification_preference"] = "ALL"
  mocks.fetchApiJson.mockImplementation(async (url: string) => url.endsWith("/users")
    ? { ...original, notification_preference: saved }
    : { notifications: [] })
  try {
    await act(async () => {
      await expect(store.preference(session, "NONE", async (_signal, dispatch) => {
        dispatch()
        throw new Error("response lost")
      })).rejects.toThrow("response lost")
    })
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
    await act(async () => {
      await store.preference(session, "NONE", async () => { saved = "NONE" })
      await store.preference(session, "ALERTS", async () => { saved = "ALERTS" })
    })
    expect(store.snapshot().uncertain).toBe(true)
    saved = "NONE"
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
    expect(store.snapshot().user?.notification_preference).toBe("NONE")
    expect(store.snapshot().uncertain).toBe(true)
  } finally {
    act(() => store.reset())
    vi.useRealTimers()
  }
})

it.each(["valid", "expired", "retired"])("shares bulk CSRF while checking the action is %s before dispatch", async (outcome) => {
  vi.resetModules()
  const { useNotifications } = await import("./use-notifications")
  const { notificationStore } = await import("./notification-reconciliation")
  const coordinator = await import("@/features/auth/account-coordination")
  const { fetchApi } = await vi.importActual<typeof import("@/lib/api/client")>("@/lib/api/client")
  let elapsed = 0
  const clock = vi.spyOn(performance, "now").mockImplementation(() => elapsed)
  let tail = Promise.resolve<unknown>(undefined)
  vi.stubGlobal("isSecureContext", true)
  vi.stubGlobal("navigator", {
    locks: { request: (_name: string, _options: unknown, run: () => unknown) => {
      const next = tail.then(() => {
        if (outcome === "expired" && coordinator.accountView().account) elapsed += 9_000
        return run()
      })
      tail = next.catch(() => undefined)
      return next
    } },
  })
  const writes: string[][] = []
  const fetch = vi.fn<typeof globalThis.fetch>(async (url, request) => {
    if (String(url).endsWith("/auth/csrf")) {
      elapsed += 1_700
      if (outcome === "retired") coordinator.leaveAccountView()
      return Response.json({ csrfToken: "fixture-csrf" })
    }
    if (request?.method === "PUT") {
      expect(new Headers(request.headers).get("X-CSRF-Token")).toBe("fixture-csrf")
      writes.push(JSON.parse(String(request.body)).ids)
      return new Response(null, { status: 204 })
    }
    return Response.json(mocks.user)
  })
  vi.stubGlobal("fetch", fetch)
  mocks.fetchApi.mockImplementation(fetchApi)
  const client = new QueryClient()
  clients.push(client)

  try {
    await coordinator.bootstrapAccount()
    notificationStore(client).observe(mocks.user!)
    const ids = Array.from({ length: 600 }, (_, index) => String(index))
    const { result } = renderHook(useNotifications, {
      wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
    })
    act(() => result.current.markAsRead(ids))
    await waitFor(() => expect(client.getMutationCache().getAll()[0]?.state.status).toBe("success"))
    expect(writes.flat()).toEqual(outcome === "valid" ? ids : [])
    expect(fetch.mock.calls.filter(([url]) => String(url).endsWith("/auth/csrf"))).toHaveLength(1)
    if (outcome === "expired") expect(mocks.error).toHaveBeenCalledWith("Could not mark all selected notifications as read.")
    else expect(mocks.error).not.toHaveBeenCalled()
  } finally {
    coordinator.leaveAccountView()
    localStorage.clear()
    sessionStorage.clear()
    clock.mockRestore()
    vi.unstubAllGlobals()
  }
})
