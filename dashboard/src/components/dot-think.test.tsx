// @vitest-environment jsdom
import { act, cleanup, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

import { DotThink, LoaderCanvas } from "./dot-think"
import {
  buildGlobe,
  buildPoints,
  drawGlobe,
  easeInOutCubic,
  glide,
  globeKey,
  globeTargets,
  lerpPlaced,
  morphGlobe,
  nearest,
  parseColor,
  radiusOf,
  rowsOf,
  runMoveLoop,
  snap,
  stepGlide,
  targetsOf,
  type Frame,
  type GlobeKey,
  type GlobeSettings,
  type GlobeShape,
} from "./dot-think-engine"

const draw = {
  setTransform: vi.fn(),
  clearRect: vi.fn(),
  beginPath: vi.fn(),
  arc: vi.fn(),
  fill: vi.fn(),
  fillRect: vi.fn(),
  getImageData: vi.fn(() => ({ data: new Uint8ClampedArray([113, 113, 122, 255]) })),
  fillStyle: "",
  globalAlpha: 1,
}

let context: typeof draw | null = draw
let frames: FrameRequestCallback[] = []
let intersect: IntersectionObserverCallback
let visibility: DocumentVisibilityState = "visible"

const media = {
  matches: false,
  addEventListener: vi.fn(),
  removeEventListener: vi.fn(),
}

class FakeObserver {
  root = null
  rootMargin = ""
  thresholds = []
  constructor(callback: IntersectionObserverCallback) {
    intersect = callback
  }
  observe() {}
  unobserve() {}
  disconnect() {}
  takeRecords(): IntersectionObserverEntry[] {
    return []
  }
}

beforeEach(() => {
  vi.clearAllMocks()
  context = draw
  frames = []
  visibility = "visible"
  media.matches = false
  media.addEventListener = vi.fn()
  media.removeEventListener = vi.fn()
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => visibility })
  Object.defineProperty(window, "devicePixelRatio", { configurable: true, value: 1 })
  vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation(() => context as never)
  vi.stubGlobal("requestAnimationFrame", (callback: FrameRequestCallback) => {
    frames.push(callback)
    return frames.length
  })
  vi.stubGlobal("cancelAnimationFrame", () => {
    frames = []
  })
  vi.stubGlobal("IntersectionObserver", FakeObserver as unknown as typeof IntersectionObserver)
  vi.stubGlobal("matchMedia", () => media)
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

function beVisible(onScreen = true) {
  act(() => {
    intersect([{ isIntersecting: onScreen } as IntersectionObserverEntry], {} as IntersectionObserver)
  })
}

function frameAt(time: number) {
  const next = frames.shift()
  expect(next).toBeDefined()
  act(() => next?.(time))
}

function runFrames(count: number, start = 16) {
  for (let i = 0; i < count && frames.length; i++) frameAt(start + i * 16)
}

describe("DotThink", () => {
  it("renders a labelled loading orb with a canvas", () => {
    render(<DotThink />)
    const orb = screen.getByRole("status", { name: "Thinking" })
    expect(orb.querySelector("canvas")).not.toBeNull()
    expect(orb.style.width).toBe("160px")
    expect(orb.style.height).toBe("160px")
  })

  it("does not publish a live region when hidden", () => {
    const { container } = render(<DotThink aria-hidden="true" />)
    const orb = container.querySelector("[aria-hidden='true']")
    expect(orb).not.toBeNull()
    expect(orb?.getAttribute("role")).toBeNull()
    expect(orb?.hasAttribute("aria-label")).toBe(false)
  })

  it("paints only once the orb is on screen, then keeps spinning", () => {
    render(<DotThink />)
    expect(frames).toHaveLength(0)

    beVisible()
    expect(frames).toHaveLength(1)
    frameAt(16)
    expect(draw.setTransform).toHaveBeenCalled()
    expect(draw.arc).toHaveBeenCalled()
    expect(frames).toHaveLength(1)

    frameAt(32)
    // The color probe clears its own 1×1 canvas, so count paints, not clears.
    expect(draw.setTransform).toHaveBeenCalledTimes(2)
    expect(draw.arc.mock.calls.length).toBeGreaterThan(2)
  })

  it("does nothing when the canvas has no 2d context", () => {
    context = null
    render(<DotThink />)
    beVisible()
    expect(frames).toHaveLength(0)
  })

  it("stops while the tab is hidden and resumes when it is visible", () => {
    render(<DotThink />)
    beVisible()
    expect(frames).toHaveLength(1)

    visibility = "hidden"
    act(() => {
      document.dispatchEvent(new Event("visibilitychange"))
    })
    expect(frames).toHaveLength(0)

    visibility = "visible"
    act(() => {
      document.dispatchEvent(new Event("visibilitychange"))
    })
    expect(frames).toHaveLength(1)
  })

  it("sleeps when scrolled out of view", () => {
    render(<DotThink />)
    beVisible()
    frameAt(16)
    beVisible(false)
    expect(frames).toHaveLength(0)
  })

  it("coasts to a stop when paused and restarts when resumed", () => {
    const { rerender } = render(<DotThink paused />)
    beVisible()
    runFrames(60)
    expect(frames).toHaveLength(0)

    rerender(<DotThink paused={false} />)
    expect(frames).toHaveLength(1)
    frameAt(16)
    expect(frames).toHaveLength(1)
  })

  it("holds still under reduced motion", () => {
    media.matches = true
    render(<DotThink />)
    beVisible()
    expect(frames).toHaveLength(1)
    frameAt(16)
    expect(frames).toHaveLength(0)
    expect(draw.arc).toHaveBeenCalled()
  })

  it("morphs between patterns and finishes the old layer", () => {
    const { rerender } = render(<DotThink pattern="rings" density={5} />)
    beVisible()
    frameAt(16)

    rerender(<DotThink pattern="grid" density={5} />)
    runFrames(40)
    rerender(<DotThink pattern="fibonacci" density={5} />)
    runFrames(80)

    expect(draw.arc).toHaveBeenCalled()
    expect(frames.length).toBeLessThanOrEqual(1)
  })

  it("resizes the canvas when the size changes", () => {
    const { rerender } = render(<DotThink size={120} />)
    beVisible()
    frameAt(16)
    rerender(<DotThink size={200} />)
    runFrames(60)
    expect(screen.getByRole("status").style.width).toBe("200px")
    expect(draw.setTransform).toHaveBeenCalled()
  })

  it("restarts the clock after a pause in frames", () => {
    render(<DotThink />)
    beVisible()
    frameAt(1_000)
    frameAt(1_016)
    expect(draw.arc).toHaveBeenCalled()
  })

  it("cleans up its observers and listeners on unmount", () => {
    const { unmount } = render(<DotThink />)
    beVisible()
    frameAt(16)
    unmount()
    expect(media.removeEventListener).toHaveBeenCalledWith("change", expect.any(Function))
  })

  it("wakes when the reduced-motion preference changes", () => {
    render(<DotThink paused />)
    beVisible()
    runFrames(40)
    expect(frames).toHaveLength(0)

    const changed = media.addEventListener.mock.calls[0]?.[1] as () => void
    act(() => changed())
    expect(frames).toHaveLength(1)
  })

  it("runs a scene that has no shape, advance, or per-target timings", () => {
    Object.defineProperty(window, "devicePixelRatio", { configurable: true, value: 0 })
    const scene = { draw: vi.fn() }
    render(
      <LoaderCanvas
        settings={{ size: 80, paused: false }}
        targets={() => ({})}
        scene={() => scene}
        label="Plain orb"
      />,
    )
    beVisible()
    frameAt(16)
    frameAt(32)
    expect(scene.draw).toHaveBeenCalledTimes(2)
  })

  it("accepts targets and a shape that appear after mount", () => {
    const seen: { v: Record<string, number>; layers: unknown[] }[] = []
    const lateShape = {}
    const scene = {
      draw: vi.fn((_ctx: CanvasRenderingContext2D, frame: { v: Record<string, number>; layers: { shape: unknown }[] }) => {
        seen.push({ v: { ...frame.v }, layers: frame.layers.map((layer) => layer.shape) })
      }),
    }
    const settings = { size: 80, paused: false }
    const { rerender } = render(
      <LoaderCanvas settings={settings} targets={() => ({})} scene={() => scene} label="Late orb" />,
    )
    beVisible()
    frameAt(16)

    rerender(
      <LoaderCanvas
        settings={settings}
        targets={() => ({ spin: 1 })}
        shape={{ key: () => "late", build: () => lateShape }}
        scene={() => scene}
        label="Late orb"
      />,
    )
    frameAt(32)

    expect(seen.at(-1)?.v.spin).toBe(1)
    expect(seen.at(-1)?.layers).toEqual([lateShape])
    expect(scene.draw).toHaveBeenCalledTimes(2)
  })
})

const settings: GlobeSettings = {
  pattern: "rings",
  dotSize: 3,
  density: 4,
  size: 100,
  tilt: 18,
  color: "#71717a",
  backOpacity: 0.2,
  paused: false,
}

describe("engine helpers", () => {
  it("steps a glide to rest and snaps once it is close", () => {
    const resting = glide(0)
    expect(stepGlide(resting, 0.016, 0.12)).toBe(false)

    const moving = glide(0)
    moving.target = 10
    expect(stepGlide(moving, 0.016, 0.12)).toBe(true)
    expect(moving.value).toBeGreaterThan(0)

    const close = glide(1 - 0.0004)
    close.target = 1
    expect(stepGlide(close, 0.5, 1)).toBe(true)
    expect(close.value).toBe(1)
    expect(close.velocity).toBe(0)

    snap(close)
    expect(close.value).toBe(1)
  })

  it("runs a move loop through its move, rest, and next move", () => {
    const loop = { at: 0, rested: 0 }
    const moves: number[] = []
    runMoveLoop(loop, 0.5, 1, 0, (_from, to) => moves.push(to))
    expect(loop.at).toBe(0.5)
    runMoveLoop(loop, 0.5, 1, 0, (_from, to) => moves.push(to))
    expect(loop.at).toBe(1)
    expect(moves.at(-1)).toBe(1)

    const rested = { at: 1, rested: 0 }
    runMoveLoop(rested, 0.25, 1, 1)
    expect(rested.rested).toBe(0.25)
    runMoveLoop(rested, 1, 1, 1)
    expect(rested.at).toBeGreaterThan(0)
    expect(rested.at).toBeLessThan(1)

    // A zero gap takes whole moves back to back, capped per frame.
    const spinning = { at: 0, rested: 0 }
    runMoveLoop(spinning, 100, 0.001, 0)
    expect(spinning.at).toBeLessThanOrEqual(1)
  })

  it("builds rings, grid, and spiral layouts", () => {
    expect(rowsOf({ ...settings, density: 0 })).toBe(3)
    const rings = buildPoints("rings", 4)
    const grid = buildPoints("grid", 4)
    const spiral = buildPoints("fibonacci", 4)
    expect(rings.points.length).toBeGreaterThan(2)
    expect(grid.points.length).toBeGreaterThan(rings.points.length - 1)
    expect(spiral.points.length).toBeGreaterThan(2)
    expect(spiral.steps).toBeGreaterThan(4)
    expect(rings.points[0]).toMatchObject({ y: 1, row: 0 })
  })

  it("links an orb to its replacement and handles a change mid-morph", () => {
    const from = buildGlobe(settings)
    const to = buildGlobe({ ...settings, pattern: "grid" })
    expect(nearest(from.points, to.points)).toHaveLength(to.points.length)

    morphGlobe(from, to, 1)
    expect(to.arrival?.from).toBe(from)
    expect(from.leaving?.to).toBe(to)

    const third = buildGlobe({ ...settings, pattern: "fibonacci" })
    morphGlobe(to, third, 0.5)
    expect(to.arrival?.frozen).toBe(0.5)

    const settled = buildGlobe({ ...settings, pattern: "rings" })
    morphGlobe(third, settled, 1)
    expect(third.arrival).toBeNull()
  })

  it("draws morphing layers, including faded-out points", () => {
    const from = buildGlobe(settings)
    const to = buildGlobe({ ...settings, pattern: "grid" })
    morphGlobe(from, to, 1)

    const frame = {
      settings,
      v: { dotSize: 3, backOpacity: 0.2, tilt: 18, alpha: 1, red: 113, green: 113, blue: 122 },
      layers: [
        { shape: from, fade: 0.2 },
        { shape: to, fade: 0.8 },
      ],
      size: 100,
      reduced: false,
    } as unknown as Frame<never, GlobeKey, GlobeShape>

    drawGlobe(draw as unknown as CanvasRenderingContext2D, frame, 40, () => (point, out) => {
      out.x = point.x
      out.y = point.y
      out.z = point.z
    })

    expect(draw.fill).toHaveBeenCalled()
    expect(draw.arc.mock.calls.length).toBeGreaterThan(0)

    // The morphing layer has arrived; a second draw drops its link to the old orb.
    frame.layers = [{ shape: to, fade: 1 }]
    drawGlobe(draw as unknown as CanvasRenderingContext2D, frame, 40, () => (point, out) => {
      out.x = point.x
      out.y = point.y
      out.z = point.z
    })
    expect(to.arrival).toBeNull()
  })

  it("maps colors, names, and targets", () => {
    const [r, g, b, a] = parseColor("#71717a")
    expect([r, g, b]).toEqual([113, 113, 122])
    expect(a).toBeCloseTo(1)

    expect(globeKey(settings)).toBe("rings:4")
    const targets = globeTargets(settings)
    expect(targets.dotSize).toBe(3)
    expect(targets).toMatchObject({ red: 113, green: 113, blue: 122 })
    expect(targetsOf({ ...settings, duration: 2, gap: 1, direction: "right" })).toMatchObject({ duration: 2, gap: 1, dir: -1 })

    const placed = { x: 0, y: 0, z: 0, size: 1, dim: 1 }
    lerpPlaced({ x: 1, y: 1, z: 1, size: 1, dim: 1 }, placed, 0.5)
    expect(placed.x).toBe(0.5)
  })

  it("eases both halves of the curve and scales the radius around lift", () => {
    expect(easeInOutCubic(0.25)).toBeLessThan(0.25)
    expect(easeInOutCubic(0.75)).toBeGreaterThan(0.75)
    expect(radiusOf({ v: { dotSize: 4 }, size: 100 } as never)).toBe(46)
    expect(radiusOf({ v: { dotSize: 4, lift: 1 }, size: 100 } as never)).toBe(23)
  })

  it("falls back when the browser cannot probe a color", async () => {
    vi.resetModules()
    context = null
    const fresh = await import("./dot-think-engine")
    expect(fresh.parseColor("#71717a")).toEqual([228, 228, 231, 1])
  })

  it("paints a leaving orb whose unpicked points fade toward the new one", () => {
    // A denser old orb leaves points nobody picked, so they fade toward the new orb.
    const from = buildGlobe({ ...settings, pattern: "grid" })
    const to = buildGlobe(settings)
    morphGlobe(from, to, 0.4)
    from.fade = 0.2
    const frame = {
      settings,
      v: { dotSize: 3, backOpacity: 0.2, tilt: 18, alpha: 1, red: 1, green: 2, blue: 3 },
      layers: [{ shape: from, fade: 0.2 }],
      size: 100,
      reduced: false,
    } as unknown as Frame<never, GlobeKey, GlobeShape>
    drawGlobe(draw as unknown as CanvasRenderingContext2D, frame, 40, () => (point, out) => {
      out.x = point.x
      out.y = point.y
      out.z = point.z
    })
    expect(draw.fill).toHaveBeenCalled()
  })
})
