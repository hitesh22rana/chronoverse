import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { ThemeToggle } from "@/components/theme-toggle";

const state = vi.hoisted(() => ({
  resolvedTheme: "light" as "light" | "dark" | undefined,
  setTheme: vi.fn(),
  reducedMotion: false,
  gsapFromTo: vi.fn(),
}));

vi.mock("next-themes", () => ({
  useTheme: () => ({ resolvedTheme: state.resolvedTheme, setTheme: state.setTheme }),
}));
vi.mock("gsap", () => ({ default: { fromTo: state.gsapFromTo } }));

type FakeTransition = {
  skipped: boolean;
  updated?: boolean;
  finished: Promise<void>;
  resolve: () => void;
  reject: (_reason?: unknown) => void;
  skipTransition: () => void;
  update: () => void;
};

function installViewTransition({ skipThrows = false, skipRunsUpdate = false } = {}) {
  const created: FakeTransition[] = [];
  const startViewTransition = vi.fn((update: () => void) => {
    let resolve!: () => void;
    let reject!: (_reason?: unknown) => void;
    const finished = new Promise<void>((res, rej) => {
      resolve = res;
      reject = rej;
    });
    const transition: FakeTransition = {
      skipped: false,
      finished,
      resolve,
      reject,
      update: () => {
        transition.updated = true;
        update();
      },
      skipTransition: () => {
        transition.skipped = true;
        // Browsers run a not-yet-run update callback when skipping.
        if (skipRunsUpdate && !transition.updated) transition.update();
        reject(new Error("skipped"));
        if (skipThrows) throw new Error("already finished");
      },
    };
    created.push(transition);
    return transition;
  });
  Object.defineProperty(document, "startViewTransition", {
    value: startViewTransition,
    configurable: true,
  });
  return { created, startViewTransition };
}

beforeEach(() => {
  vi.clearAllMocks();
  state.resolvedTheme = "light";
  state.reducedMotion = false;
  vi.stubGlobal(
    "matchMedia",
    vi.fn((query: string) => ({ matches: query.includes("reduce") ? state.reducedMotion : false })),
  );
  document.documentElement.classList.remove("dark");
  document.documentElement.removeAttribute("style");
  document.documentElement.removeAttribute("data-theme-transition");
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  // @ts-expect-error -- the API is optional in jsdom.
  delete document.startViewTransition;
});

it.each([
  ["light", "dark"],
  ["dark", "light"],
  [undefined, "dark"],
] as const)("labels the toggle for the resolved %s theme", (resolved, next) => {
  state.resolvedTheme = resolved;
  render(<ThemeToggle />);

  expect(screen.getByRole("button", { name: `Switch to ${next} theme` })).toBeTruthy();
});

it("switches instantly when reduced motion is requested", async () => {
  state.reducedMotion = true;
  const user = userEvent.setup();
  render(<ThemeToggle />);

  await user.click(screen.getByRole("button", { name: "Switch to dark theme" }));

  expect(state.setTheme).toHaveBeenCalledExactlyOnceWith("dark");
  expect(document.documentElement.classList.contains("dark")).toBe(false);
});

it("switches instantly when View Transitions are unavailable", async () => {
  const user = userEvent.setup();
  render(<ThemeToggle />);

  await user.click(screen.getByRole("button", { name: "Switch to dark theme" }));

  expect(state.setTheme).toHaveBeenCalledExactlyOnceWith("dark");
});

it("grows the new theme from the toggle inside a view transition", async () => {
  const { created, startViewTransition } = installViewTransition();
  const user = userEvent.setup();
  render(<ThemeToggle />);
  const toggle = screen.getByRole("button", { name: "Switch to dark theme" });

  await user.click(toggle);

  expect(startViewTransition).toHaveBeenCalledOnce();
  // The theme is applied by the transition callback so the incoming
  // snapshot already renders the new theme.
  expect(state.setTheme).not.toHaveBeenCalled();
  expect(document.documentElement.classList.contains("dark")).toBe(false);
  expect(document.documentElement.dataset.themeTransition).toBe("true");
  expect(state.gsapFromTo).toHaveBeenCalledWith(
    toggle,
    { scale: 0.9 },
    expect.objectContaining({ scale: 1, ease: "back.out(3)" }),
  );

  created[0].update();

  expect(document.documentElement.classList.contains("dark")).toBe(true);
  expect(document.documentElement.style.colorScheme).toBe("dark");
  expect(state.setTheme).toHaveBeenCalledExactlyOnceWith("dark");
  expect(document.documentElement.style.getPropertyValue("--theme-reveal-radius")).toMatch(/px$/);

  created[0].resolve();
  await vi.waitFor(() => expect(document.documentElement.dataset.themeTransition).toBeUndefined());
});

it("alternates themes when clicked twice during one reveal", async () => {
  const { created, startViewTransition } = installViewTransition();
  const user = userEvent.setup();
  render(<ThemeToggle />);
  const toggle = screen.getByRole("button", { name: "Switch to dark theme" });

  await user.click(toggle);
  await user.click(toggle);

  expect(created).toHaveLength(2);
  expect(created[0].skipped).toBe(true);

  // Resolve the first one so its rejection is consumed.
  created[1].update();

  expect(document.documentElement.classList.contains("dark")).toBe(false);
  expect(state.setTheme).toHaveBeenLastCalledWith("light");
  expect(startViewTransition).toHaveBeenCalledTimes(2);
});

it("keeps the latest target when an older callback and resolvedTheme settle", async () => {
  const { created } = installViewTransition();
  const user = userEvent.setup();
  const { rerender } = render(<ThemeToggle />);
  const toggle = screen.getByRole("button", { name: "Switch to dark theme" });

  await user.click(toggle); // request dark
  await user.click(toggle); // request light

  // A skipped transition still runs its callback; it must not commit.
  created[0].update();
  expect(state.setTheme).not.toHaveBeenCalled();
  expect(document.documentElement.classList.contains("dark")).toBe(false);

  // Nor may a resolvedTheme update overwrite the pending light target.
  state.resolvedTheme = "dark";
  rerender(<ThemeToggle />);
  await user.click(screen.getByRole("button", { name: "Switch to dark theme" }));

  created[2].update();
  expect(state.setTheme).toHaveBeenLastCalledWith("dark");
});

it("labels the next click while a reveal is pending", async () => {
  installViewTransition();
  const user = userEvent.setup();
  render(<ThemeToggle />);

  await user.click(screen.getByRole("button", { name: "Switch to dark theme" }));

  // The next click would ask for light again, even though dark has not
  // committed yet.
  expect(screen.getByRole("button", { name: "Switch to light theme" })).toBeTruthy();
});

it("skips a finished transition even if the handle throws", async () => {
  const { created } = installViewTransition({ skipThrows: true });
  const user = userEvent.setup();
  render(<ThemeToggle />);
  const toggle = screen.getByRole("button", { name: "Switch to dark theme" });

  await user.click(toggle);
  await user.click(toggle);

  expect(created).toHaveLength(2);
});

it("clears an active reveal when reduced motion turns on mid-transition", async () => {
  const { created } = installViewTransition();
  const user = userEvent.setup();
  render(<ThemeToggle />);
  const toggle = screen.getByRole("button", { name: "Switch to dark theme" });

  await user.click(toggle);
  expect(document.documentElement.dataset.themeTransition).toBe("true");

  state.reducedMotion = true;
  await user.click(toggle);

  expect(created).toHaveLength(1);
  expect(created[0].skipped).toBe(true);
  expect(state.setTheme).toHaveBeenLastCalledWith("light");
  expect(document.documentElement.dataset.themeTransition).toBeUndefined();
  expect(document.documentElement.style.getPropertyValue("--theme-reveal-radius")).toBe("");
});

it("stops an in-flight reveal on unmount", async () => {
  const { created } = installViewTransition({ skipThrows: true });
  const user = userEvent.setup();
  const { unmount } = render(<ThemeToggle />);

  await user.click(screen.getByRole("button", { name: "Switch to dark theme" }));
  expect(() => unmount()).not.toThrow();
  expect(created[0].skipped).toBe(true);
});

it("does not commit a pending reveal when unmount skipping runs its callback", async () => {
  const { created } = installViewTransition({ skipRunsUpdate: true });
  const user = userEvent.setup();
  const { unmount } = render(<ThemeToggle />);

  await user.click(screen.getByRole("button", { name: "Switch to dark theme" }));
  unmount();

  expect(created[0].updated).toBe(true);
  expect(state.setTheme).not.toHaveBeenCalled();
  expect(document.documentElement.classList.contains("dark")).toBe(false);
});

it("unmounts cleanly when no reveal is running", () => {
  const { unmount } = render(<ThemeToggle />);

  expect(() => unmount()).not.toThrow();
});
