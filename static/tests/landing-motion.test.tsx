import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { LandingMotion } from "@/components/landing-motion";

type MotionContext = { conditions: { motionOk: boolean; isDesktop: boolean } };
type MotionHandler = (_context: MotionContext) => void | (() => void);

const fake = vi.hoisted(() => ({
  handler: null as MotionHandler | null,
  revert: vi.fn(),
  refresh: vi.fn(),
  timelineOpts: [] as Array<Record<string, unknown> | undefined>,
  tickCalls: [] as Array<() => void>,
  counterFlushes: [] as Array<() => void>,
  pulseX: [] as Array<() => number>,
  toCount: 0,
  fromToCount: 0,
}));

vi.mock("gsap/ScrollTrigger", () => ({ ScrollTrigger: { refresh: fake.refresh } }));
vi.mock("gsap", () => ({
  default: {
    registerPlugin: vi.fn(),
    matchMedia: () => ({
      add: (_queries: unknown, handler: MotionHandler) => {
        fake.handler = handler;
      },
      revert: fake.revert,
    }),
    timeline: (opts?: Record<string, unknown>) => {
      fake.timelineOpts.push(opts);
      const timeline: {
        fromTo: ReturnType<typeof vi.fn>;
        to: ReturnType<typeof vi.fn>;
        call: ReturnType<typeof vi.fn>;
      } = {
        fromTo: vi.fn(() => timeline),
        to: vi.fn(() => timeline),
        call: vi.fn((cb: () => void) => {
          fake.tickCalls.push(cb);
          return timeline;
        }),
      };
      return timeline;
    },
    to: (target: unknown, vars: { value?: number; onUpdate?: () => void }) => {
      fake.toCount += 1;
      if (vars?.onUpdate) {
        fake.counterFlushes.push(() => {
          (target as { value: number }).value = vars.value ?? 0;
          vars.onUpdate?.();
        });
      }
    },
    fromTo: (_target: unknown, _from: unknown, vars: { x?: () => number }) => {
      fake.fromToCount += 1;
      if (typeof vars?.x === "function") fake.pulseX.push(vars.x);
    },
    utils: {
      toArray: (selector: string) => Array.from(document.querySelectorAll(selector)),
    },
  },
}));
vi.mock("@gsap/react", async () => {
  const { useEffect } = await import("react");
  return {
    useGSAP: (callback: () => void | (() => void)) => {
      // Stand-in for useGSAP's run-once-on-mount semantics.
      // eslint-disable-next-line react-hooks/exhaustive-deps
      useEffect(() => callback(), []);
    },
  };
});

function fullFixture() {
  return (
    <div>
      <span data-enter>Enter</span>
      <span data-tick>first-tick</span>
      <div className="hero-word">chronoverse</div>
      <strong data-count="5">5</strong>
      <strong data-count="1" data-suffix="+">1+</strong>
      <span className="tagline-word">Every</span>
      <span className="tagline-word">run</span>
      <span>
        <span className="flow-pulse" />
      </span>
      <code data-term-line>line</code>
      <div data-lifecycle>
        <span className="lifecycle-progress" />
        <div data-stage>01</div>
        <div data-stage>02</div>
      </div>
    </div>
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  fake.handler = null;
  fake.timelineOpts = [];
  fake.tickCalls = [];
  fake.counterFlushes = [];
  fake.pulseX = [];
  fake.toCount = 0;
  fake.fromToCount = 0;
  vi.stubGlobal("matchMedia", vi.fn(() => ({ matches: false })));
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("renders children untouched when matchMedia is unavailable", () => {
  vi.stubGlobal("matchMedia", undefined);
  render(<LandingMotion>{fullFixture()}</LandingMotion>);

  expect(screen.getByText("Enter")).toBeTruthy();
  expect(fake.handler).toBeNull();
});

it("does not animate when reduced motion is preferred", () => {
  render(<LandingMotion>{fullFixture()}</LandingMotion>);
  const cleanupHandler = fake.handler?.({ conditions: { motionOk: false, isDesktop: true } });

  expect(cleanupHandler).toBeUndefined();
  expect(fake.toCount).toBe(0);
  expect(fake.fromToCount).toBe(0);
  expect(screen.getByText("first-tick")).toBeTruthy();
});

it("runs the desktop motion set: counters, ticker, pulses, and pinned lifecycle", () => {
  const removeSpy = vi.spyOn(window, "removeEventListener");
  const view = render(<LandingMotion>{fullFixture()}</LandingMotion>);
  const cleanupHandler = fake.handler?.({ conditions: { motionOk: true, isDesktop: true } });

  expect(fake.fromToCount).toBeGreaterThan(0);

  for (const flush of fake.counterFlushes) flush();
  const counts = Array.from(document.querySelectorAll<HTMLElement>("[data-count]")).map((el) => el.textContent);
  expect(counts).toEqual(["5", "1+"]);

  fake.tickCalls[0]();
  expect(document.querySelector("[data-tick]")?.textContent).toBe("job.lease · renewed by execution-worker-2");

  expect(fake.pulseX.length).toBeGreaterThan(0);
  expect(typeof fake.pulseX[0]()).toBe("number");

  const pinTimeline = fake.timelineOpts.find((opts) => {
    const trigger = opts?.scrollTrigger as Record<string, unknown> | undefined;
    return trigger?.pin === true;
  });
  expect(pinTimeline).toBeTruthy();

  window.dispatchEvent(new Event("load"));
  expect(fake.refresh).toHaveBeenCalled();

  // Simulate a count stranded mid-animation by a reduced-motion flip:
  // cleanup must restore the server-rendered numbers, not the partial ones.
  const countEls = Array.from(document.querySelectorAll<HTMLElement>("[data-count]"));
  countEls[0].textContent = "2";
  countEls[1].textContent = "0";

  expect(typeof cleanupHandler).toBe("function");
  (cleanupHandler as () => void)();
  expect(removeSpy).toHaveBeenCalledWith("load", expect.any(Function));
  expect(countEls.map((el) => el.textContent)).toEqual(["5", "1+"]);

  view.unmount();
  expect(fake.revert).toHaveBeenCalled();
});

it("skips the pin on smaller screens", () => {
  render(<LandingMotion>{fullFixture()}</LandingMotion>);
  fake.handler?.({ conditions: { motionOk: true, isDesktop: false } });

  const hasPin = fake.timelineOpts.some((opts) => {
    const trigger = opts?.scrollTrigger as Record<string, unknown> | undefined;
    return trigger?.pin === true;
  });
  expect(hasPin).toBe(false);
  expect(fake.counterFlushes.length).toBeGreaterThan(0);
});

it("tolerates missing optional nodes", () => {
  render(
    <LandingMotion>
      <p>bare</p>
    </LandingMotion>,
  );

  expect(() => fake.handler?.({ conditions: { motionOk: true, isDesktop: true } })).not.toThrow();
  expect(screen.getByText("bare")).toBeTruthy();
  expect(fake.tickCalls).toHaveLength(0);
});
