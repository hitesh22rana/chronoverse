// Shared engine for the DotThink canvas orb: geometry, easing, and the frame loop.

type Settings = GlobeSettings & { duration: number; gap: number; direction: "left" | "right" };

/** Every number the drawing reads, as the latest props want it. */
export function targetsOf(s: Settings) {
  return { ...globeTargets(s), ...thinkMotion.targets(s) };
}

/**
 * Glide times are a spring's time constant, not a duration: a glide is about 90% of the way to its target
 * after twice its time, so `SETTLE` reads as a ~240ms change.
 */

/** Seconds (roughly) a changed prop takes to glide to its new value: size, spacing, timing and the like. */
const SETTLE = 0.12;

/** Color and opacity: faster, since nothing moves (~150ms). */
const FADE_SETTLE = 0.075;

/** Changing animation: one motion blending into the next (~300ms). */
const BLEND_SETTLE = 0.15;

/** Pausing: seconds (roughly) the animation takes to coast to a stop (~300ms). */
const STOP_SETTLE = 0.15;

/** Resuming: seconds (roughly) the animation takes to get back up to speed (~400ms). */
const START_SETTLE = 0.2;

/** A value that glides toward its target on a critically damped spring: no jump, no overshoot. */
type Glide = { value: number; velocity: number; target: number };

export function glide(value: number): Glide {
  return { value, velocity: 0, target: value };
}

export function snap(g: Glide) {
  g.value = g.target;
  g.velocity = 0;
}

/** Moves `g` toward its target. Returns false once it has arrived and is at rest. */
export function stepGlide(g: Glide, dt: number, time: number) {
  if (g.value === g.target && g.velocity === 0) return false;
  const omega = 2 / time;
  const x = omega * dt;
  const decay = 1 / (1 + x + 0.48 * x * x + 0.235 * x * x * x);
  const change = g.value - g.target;
  const temp = (g.velocity + omega * change) * dt;
  g.velocity = (g.velocity - omega * temp) * decay;
  g.value = g.target + (change + temp) * decay;
  if (Math.abs(g.value - g.target) < 1e-3 && Math.abs(g.velocity) < 1e-3) snap(g);
  return true;
}

/** The glided value of every target, plus the canvas `size` and the pause `rate` (0 paused, 1 running). */
type Values<K extends string> = Record<K | "size" | "rate", number>;

/** What a scene sees each frame. `layers` holds every shape on screen; more than one while a change cross-fades. */
export interface Frame<S, K extends string, L> {
  settings: S;
  v: Values<K>;
  layers: { shape: L; fade: number }[];
  size: number;
  /** The viewer asked for reduced motion: the clock holds still, so a scene that ends somewhere should jump there. */
  reduced: boolean;
}

export interface Scene<S, K extends string, L> {
  /** Moves the scene's own clock on by `dt` seconds. Scale by `v.rate` so pausing coasts to a stop. */
  advance?(_dt: number, _frame: Frame<S, K, L>): void;
  /** Paints one frame onto a cleared canvas, already scaled to `size` px. */
  draw(_ctx: CanvasRenderingContext2D, _frame: Frame<S, K, L>): void;
}

export type LoaderShape<S, L> = {
  key: (_s: NoInfer<S>) => string;
  build: (_s: NoInfer<S>) => L;
  morph?: (_from: L, _to: L, _fade: number) => void;
  settle?: number;
};

export type LoaderSettle<K extends string> = Partial<Record<K | "size", number>>;

export type LoaderPause = { stop: number; start: number };

interface EngineLatest<S extends { size: number; paused: boolean }, K extends string, L> {
  settings: S;
  targets: (_s: NoInfer<S>) => Record<K, number>;
  shape?: LoaderShape<S, L>;
  settle?: LoaderSettle<K>;
  pause?: LoaderPause;
  scene: () => Scene<NoInfer<S>, K, L>;
}

type ShapeLayer<L> = { key: string; shape: L; fade: Glide };

/** Everything the canvas loop reads between frames, in one mutable record. */
interface LoaderEngine<S extends { size: number; paused: boolean }, K extends string, L> {
  wrapper: HTMLDivElement;
  canvas: HTMLCanvasElement;
  ctx: CanvasRenderingContext2D;
  dpr: number;
  reduceMotion: MediaQueryList;
  latest: { current: EngineLatest<S, K, L> };
  scene: Scene<S, K, L>;
  glides: Record<string, Glide>;
  glideKeys: string[];
  glideList: Glide[];
  v: Values<K>;
  shapes: ShapeLayer<L>[];
  layers: { shape: L; fade: number }[];
  frameInfo: Frame<S, K, L>;
  shownSize: number;
  frame: number;
  last: number;
  onScreen: boolean;
}

function targetsNow<S extends { size: number; paused: boolean }, K extends string, L>(latest: EngineLatest<S, K, L>) {
  const { settings: s, targets } = latest;
  return { ...targets(s), size: s.size, rate: s.paused ? 0 : 1 } as Record<string, number>;
}

export function createEngine<S extends { size: number; paused: boolean }, K extends string, L>({
  wrapper,
  canvas,
  ctx,
  latest,
}: {
  wrapper: HTMLDivElement;
  canvas: HTMLCanvasElement;
  ctx: CanvasRenderingContext2D;
  latest: { current: EngineLatest<S, K, L> };
}): LoaderEngine<S, K, L> {
  const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)");
  const { settings: first, shape: shapeOf, scene: makeScene } = latest.current;
  const glides: Record<string, Glide> = {};
  for (const [k, value] of Object.entries(targetsNow(latest.current))) glides[k] = glide(value);
  const glideKeys = Object.keys(glides);
  const v = {} as Values<K>;
  const layers: { shape: L; fade: number }[] = [];
  return {
    wrapper,
    canvas,
    ctx,
    dpr: Math.min(window.devicePixelRatio || 1, 3),
    reduceMotion,
    latest,
    scene: makeScene(),
    glides,
    glideKeys,
    glideList: glideKeys.map((k) => glides[k]),
    v,
    shapes: shapeOf ? [{ key: shapeOf.key(first), shape: shapeOf.build(first), fade: glide(1) }] : [],
    layers,
    frameInfo: { settings: first, v, layers, size: 1, reduced: reduceMotion.matches },
    shownSize: -1,
    frame: 0,
    last: 0,
    onScreen: false,
  };
}

function readFrame<S extends { size: number; paused: boolean }, K extends string, L>(engine: LoaderEngine<S, K, L>) {
  const { glideKeys, glideList, v, frameInfo, shapes, layers, latest, reduceMotion } = engine;
  for (let i = 0; i < glideKeys.length; i++) (v as Record<string, number>)[glideKeys[i]] = glideList[i].value;
  frameInfo.settings = latest.current.settings;
  layers.length = shapes.length;
  for (let i = 0; i < shapes.length; i++) {
    let layer = layers[i];
    if (!layer) {
      layer = { shape: shapes[i].shape, fade: 0 };
      layers[i] = layer;
    }
    layer.shape = shapes[i].shape;
    layer.fade = shapes[i].fade.value;
  }
  frameInfo.size = Math.max(1, v.size);
  frameInfo.reduced = reduceMotion.matches;
}

function syncFrame<S extends { size: number; paused: boolean }, K extends string, L>(engine: LoaderEngine<S, K, L>) {
  const { latest, glides, shapes, reduceMotion } = engine;
  const { settings: s, shape: shapeOf } = latest.current;
  for (const [k, value] of Object.entries(targetsNow(latest.current))) {
    glides[k].target = value;
  }
  if (shapeOf) {
    const key = shapeOf.key(s);
    if (key !== shapes[shapes.length - 1].key) {
      for (const shape of shapes) shape.fade.target = 0;
      const fade = glide(0);
      fade.target = 1;
      const prev = shapes[shapes.length - 1];
      const next = { key, shape: shapeOf.build(s), fade };
      shapeOf.morph?.(prev.shape, next.shape, prev.fade.value);
      shapes.push(next);
    }
  }
  if (reduceMotion.matches) {
    glides.rate.target = 0;
    for (const g of Object.values(glides)) snap(g);
    for (const shape of shapes) snap(shape.fade);
  }
}

function drawFrame<S extends { size: number; paused: boolean }, K extends string, L>(engine: LoaderEngine<S, K, L>) {
  readFrame(engine);
  const { canvas, ctx, dpr, scene, frameInfo, wrapper } = engine;
  const size = frameInfo.size;
  if (size !== engine.shownSize) {
    engine.shownSize = size;
    wrapper.style.width = wrapper.style.height = `${size}px`;
    canvas.style.width = canvas.style.height = `${size}px`;
    const px = Math.round(size * dpr);
    // Both sides: a fresh canvas is 300×150, so its width alone can already match (size 150 at 2x).
    if (canvas.width !== px || canvas.height !== px) canvas.width = canvas.height = px;
  }
  ctx.setTransform(canvas.width / size, 0, 0, canvas.width / size, 0, 0);
  ctx.clearRect(0, 0, size, size);
  scene.draw(ctx, frameInfo);
  ctx.globalAlpha = 1;
}

function glideTime(
  key: string,
  g: Glide,
  times: Partial<Record<string, number>>,
  pause?: { stop: number; start: number },
) {
  if (key === "rate") {
    return g.target > 0 ? (pause?.start ?? START_SETTLE) : (pause?.stop ?? STOP_SETTLE);
  }
  return times[key] ?? SETTLE;
}

function visibleNow<S extends { size: number; paused: boolean }, K extends string, L>(engine: LoaderEngine<S, K, L>) {
  return engine.onScreen && document.visibilityState === "visible";
}

function stepFrame<S extends { size: number; paused: boolean }, K extends string, L>(engine: LoaderEngine<S, K, L>, now: number) {
  const dt = engine.last ? Math.min(0.1, (now - engine.last) / 1000) : 0;
  engine.last = now;
  const times: Partial<Record<string, number>> = engine.latest.current.settle ?? {};
  const pauseTimes = engine.latest.current.pause;
  let moving = false;
  for (let i = 0; i < engine.glideKeys.length; i++) {
    const g = engine.glideList[i];
    if (stepGlide(g, dt, glideTime(engine.glideKeys[i], g, times, pauseTimes))) moving = true;
  }
  const shapeSettle = engine.latest.current.shape?.settle ?? BLEND_SETTLE;
  for (const shape of engine.shapes) {
    if (stepGlide(shape.fade, dt, shapeSettle)) moving = true;
  }
  // Only rebuilt on the frame a faded-out shape finishes, not every frame.
  if (engine.shapes.some((shape) => shape.fade.target <= 0 && shape.fade.value <= 0)) {
    engine.shapes = engine.shapes.filter((shape) => shape.fade.target > 0 || shape.fade.value > 0);
  }

  if (engine.scene.advance) {
    readFrame(engine);
    engine.scene.advance(dt, engine.frameInfo);
  }
  drawFrame(engine);
  // Sleep once everything has settled and the animation is paused, or nobody can see it.
  engine.frame = visibleNow(engine) && (moving || engine.glides.rate.value > 0)
    ? requestAnimationFrame((time) => stepFrame(engine, time))
    : 0;
}

export function wakeEngine<S extends { size: number; paused: boolean }, K extends string, L>(engine: LoaderEngine<S, K, L>) {
  syncFrame(engine);
  if (engine.frame || !visibleNow(engine)) return;
  engine.last = 0;
  engine.frame = requestAnimationFrame((time) => stepFrame(engine, time));
}

function sleepOrWakeEngine<S extends { size: number; paused: boolean }, K extends string, L>(engine: LoaderEngine<S, K, L>) {
  if (visibleNow(engine)) {
    wakeEngine(engine);
    return;
  }
  cancelAnimationFrame(engine.frame);
  engine.frame = 0;
}

/** Starts the frame loop and observers; the returned cleanup stops them. */
export function startEngine<S extends { size: number; paused: boolean }, K extends string, L>(engine: LoaderEngine<S, K, L>) {
  const observer = new IntersectionObserver(
    (entries) => {
      engine.onScreen = entries[entries.length - 1].isIntersecting;
      sleepOrWakeEngine(engine);
    },
    { rootMargin: "64px" },
  );
  observer.observe(engine.wrapper);

  const wake = () => wakeEngine(engine);
  const visibility = () => sleepOrWakeEngine(engine);
  engine.reduceMotion.addEventListener("change", wake);
  document.addEventListener("visibilitychange", visibility);
  syncFrame(engine);
  return () => {
    cancelAnimationFrame(engine.frame);
    observer.disconnect();
    engine.reduceMotion.removeEventListener("change", wake);
    document.removeEventListener("visibilitychange", visibility);
  };
}


let probe: CanvasRenderingContext2D | null = null;

/** Resolves any CSS color to sRGB [r, g, b, a] by painting it into one pixel, so it can be blended. */
export function parseColor(color: string): [number, number, number, number] {
  if (!probe) probe = document.createElement("canvas").getContext("2d", { willReadFrequently: true });
  if (!probe) return [228, 228, 231, 1];
  probe.clearRect(0, 0, 1, 1);
  probe.fillStyle = "#000"; // An invalid color leaves fillStyle as it was, so start from a known one.
  probe.fillStyle = color;
  probe.fillRect(0, 0, 1, 1);
  const [r, g, b, a] = probe.getImageData(0, 0, 1, 1).data;
  return [r, g, b, a / 255];
}

/** A CSS color as glide targets, so a color change blends instead of jumping. */
export function colorTargets(color: string) {
  const [red, green, blue, alpha] = parseColor(color);
  return { red, green, blue, alpha };
}

/** The blended color as an opaque CSS color; its alpha is applied per dot through globalAlpha. */
export function rgb(v: { red: number; green: number; blue: number }) {
  return `rgb(${v.red} ${v.green} ${v.blue})`;
}

/** How the dots are laid out on the sphere. */
type GlobePattern = "rings" | "fibonacci" | "grid";

/** Props every dot sphere takes. */
export interface GlobeSettings {
  pattern: GlobePattern;
  dotSize: number;
  density: number;
  size: number;
  tilt: number;
  color: string;
  backOpacity: number;
  paused: boolean;
}

/**
 * A point on the unit sphere. `row` is its latitude row from the top (0 to `rows`); `step` is its
 * place in the pattern's own order, which on the spiral winds down the arms instead of the rows.
 */
export type GlobePoint = { x: number; y: number; z: number; row: number; step: number };

/** Where `place` puts a point before the tilt, plus how much it shrinks (`size`) and dims (`dim`). */
export type Placed = { x: number; y: number; z: number; size: number; dim: number };

/** Back dots are drawn at this fraction of `dotSize`. */
const BACK_SCALE = 0.35;

/** Rows the spiral stripe drops over one full turn around the orb, as a fraction of all rows. */
const SPIRAL_PITCH = 0.5;

export function rowsOf(s: GlobeSettings) {
  return Math.max(3, Math.round(s.density));
}

export function buildPoints(pattern: GlobePattern, rows: number) {
  const points: GlobePoint[] = [];

  if (pattern === "fibonacci") {
    // The spiral has no rows, so band dots by height into rows, and let the step follow its arms:
    // mixing height with how far around the orb a dot sits turns a wave into a diagonal stripe
    // winding down the sphere. The stripe's seam (where "around" wraps) sits at the back, where the dots are faintest.
    const count = Math.round(rows * rows * 1.25);
    const golden = Math.PI * (3 - Math.sqrt(5));
    const pitch = rows * SPIRAL_PITCH;
    for (let i = 0; i < count; i++) {
      const y = 1 - ((i + 0.5) / count) * 2;
      const r = Math.sqrt(1 - y * y);
      const a = i * golden;
      const x = Math.cos(a) * r;
      const z = Math.sin(a) * r;
      const around = Math.atan2(-x, z) / (Math.PI * 2) + 0.5;
      points.push({ x, y, z, row: Math.round(((1 - y) / 2) * rows), step: ((1 - y) / 2) * rows + around * pitch });
    }
    return { points, steps: rows + pitch };
  }

  // Rings and grid share latitude rows; each row moves as one, so its step is its row number.
  // Poles get a single dot each.
  points.push({ x: 0, y: 1, z: 0, row: 0, step: 0 }, { x: 0, y: -1, z: 0, row: rows, step: rows });
  const cols = rows * 2;
  for (let i = 1; i < rows; i++) {
    const lat = Math.PI / 2 - (i / rows) * Math.PI;
    const y = Math.sin(lat);
    const r = Math.cos(lat);
    // Rings keep even spacing along each row; grid keeps meridians aligned.
    const n = pattern === "grid" ? cols : Math.max(1, Math.round(cols * r));
    const offset = pattern === "grid" ? 0 : (i % 2) * (Math.PI / n);
    for (let j = 0; j < n; j++) {
      const a = (j / n) * Math.PI * 2 + offset;
      points.push({ x: Math.cos(a) * r, y, z: Math.sin(a) * r, row: i, step: i });
    }
  }
  return { points, steps: rows };
}

/** The sphere's points, plus scratch space for projecting and depth-sorting them each frame. */
export interface GlobeShape {
  pattern: GlobePattern;
  points: GlobePoint[];
  rows: number;
  /** The last step on the orb, so a sweep from step 0 to `steps` crosses all of it. */
  steps: number;
  placed: Placed[];
  order: number[];
  // Each row's own spin angle, for animations that turn rows separately. Accumulated so
  // timing changes mid-turn bend the motion instead of jumping it.
  rowAngles: Float64Array;
  rowSin: Float64Array;
  rowCos: Float64Array;
  /** This orb's fade as of the last frame: 0 to 1 while it morphs in, 1 to 0 while it morphs out. */
  fade: number;
  /** Set while this orb morphs in: each point sets off from `from`'s point `source[i]`. */
  arrival: { from: GlobeShape; source: Int32Array; frozen: number | null } | null;
  /**
   * Set while this orb morphs out. Points some new point set off from (`kept`) hand over to it at once;
   * the rest travel into `to`'s point `target[i]` and fade on the way.
   */
  leaving: { to: GlobeShape; target: Int32Array; kept: Uint8Array; start: number } | null;
}

export function buildGlobe(s: GlobeSettings): GlobeShape {
  const rows = rowsOf(s);
  const { points, steps } = buildPoints(s.pattern, rows);
  return {
    pattern: s.pattern,
    points,
    rows,
    steps,
    placed: points.map((): Placed => ({ x: 0, y: 0, z: 0, size: 1, dim: 1 })),
    order: points.map((_, i) => i),
    rowAngles: new Float64Array(rows + 1),
    rowSin: new Float64Array(rows + 1),
    rowCos: new Float64Array(rows + 1).fill(1),
    fade: 1,
    arrival: null,
    leaving: null,
  };
}

/** For each point in `to`, the closest point in `from` on the sphere. */
export function nearest(from: GlobePoint[], to: GlobePoint[]) {
  const out = new Int32Array(to.length);
  for (let i = 0; i < to.length; i++) {
    const p = to[i];
    let best = -Infinity;
    for (let j = 0; j < from.length; j++) {
      const q = from[j];
      const dot = p.x * q.x + p.y * q.y + p.z * q.z;
      if (dot > best) {
        best = dot;
        out[i] = j;
      }
    }
  }
  return out;
}

/**
 * Links an orb to the one replacing it, so the same dots travel into the new layout instead of
 * the two cross-fading. Every new dot sets off from its closest old dot; old dots no new one picked
 * glide into their closest new dot and fade out there.
 */
export function morphGlobe(from: GlobeShape, to: GlobeShape, fade: number) {
  // A change mid-morph: hold the old orb where it got to, and set off from there.
  if (from.arrival) {
    if (fade < 1) from.arrival.frozen = fade;
    else from.arrival = null;
  }
  const source = nearest(from.points, to.points);
  const kept = new Uint8Array(from.points.length);
  for (const j of source) kept[j] = 1;
  to.arrival = { from, source, frozen: null };
  from.leaving = { to, target: nearest(to.points, from.points), kept, start: Math.max(1e-3, fade) };
}

/** Identifies an orb's geometry; a pattern or density change morphs the old orb's dots into the new one. */
export function globeKey(s: GlobeSettings) {
  return `${s.pattern}:${rowsOf(s)}`;
}

/**
 * Dots only travel to their nearest spot in the new layout, a short way, so a pattern or density change
 * takes the same ~300ms as switching animation: every structural change in the row blends at one pace.
 */
export const globeShape = { key: globeKey, build: buildGlobe, morph: morphGlobe, settle: BLEND_SETTLE };

/** The globe's own glide targets; spread these into a component's targets. */
export function globeTargets(s: GlobeSettings) {
  return { ...colorTargets(s.color), dotSize: s.dotSize, tilt: s.tilt, backOpacity: s.backOpacity };
}

export type GlobeKey = keyof ReturnType<typeof globeTargets>;

export function lerpPlaced(a: Placed, b: Placed, t: number) {
  b.x = a.x + (b.x - a.x) * t;
  b.y = a.y + (b.y - a.y) * t;
  b.z = a.z + (b.z - a.z) * t;
  b.size = a.size + (b.size - a.size) * t;
  b.dim = a.dim + (b.dim - a.dim) * t;
}

/**
 * Places, tilts, depth-sorts and paints every orb on screen. `placeFor` is called once per orb and
 * returns how to place each of its points; far dots shrink and fade, so only placement varies.
 * While a pattern changes, dots are placed partway between the old orb's motion and the new one's.
 */
export function drawGlobe<S, K extends string, L extends GlobeShape>(
  ctx: CanvasRenderingContext2D,
  { v, layers, size }: Frame<S, K | GlobeKey, L>,
  radius: number,
  placeFor: (_shape: L) => (_point: GlobePoint, _out: Placed) => void,
) {
  const dotSize = Math.max(0, v.dotSize);
  const backOpacity = v.backOpacity;
  const center = size / 2;
  const tiltRad = (v.tilt * Math.PI) / 180;
  const sinT = Math.sin(tiltRad);
  const cosT = Math.cos(tiltRad);

  const placers = new Map<L, (_point: GlobePoint, _out: Placed) => void>();
  // The last orb asked for and its placer: nearly every lookup is the same orb as the one before, so this skips
  // the map for almost every dot.
  let lastShape: L | null = null;
  let lastPlace: ((_point: GlobePoint, _out: Placed) => void) | null = null;
  const placerOf = (shape: L) => {
    if (shape === lastShape) return lastPlace!;
    let place = placers.get(shape);
    if (!place) placers.set(shape, (place = placeFor(shape)));
    lastShape = shape;
    lastPlace = place;
    return place;
  };
  const scratch: Placed[] = [];
  const toward: Placed = { x: 0, y: 0, z: 0, size: 1, dim: 1 };

  /** Where point `i` shows: its own motion, or partway there from the orb it is morphing in from. */
  const placeAt = (shape: L, i: number, out: Placed, depth = 0) => {
    out.size = out.dim = 1;
    placerOf(shape)(shape.points[i], out);
    const arrival = shape.arrival;
    if (!arrival) return;
    const t = arrival.frozen ?? shape.fade;
    if (t >= 1) return;
    const start = (scratch[depth] ??= { x: 0, y: 0, z: 0, size: 1, dim: 1 });
    placeAt(arrival.from as L, arrival.source[i], start, depth + 1);
    lerpPlaced(start, out, t);
  };

  for (const layer of layers) {
    const { shape } = layer;
    shape.fade = layer.fade;
    // Arrived: let go of the old orb.
    if (shape.arrival && !shape.leaving && shape.fade >= 1) shape.arrival = null;
  }

  ctx.fillStyle = rgb(v);
  for (const { shape, fade } of layers) {
    const { points, placed, order, leaving } = shape;
    // 1 while a leaving orb's unpicked dots are still fully on, down to 0 as they arrive.
    const keep = leaving ? Math.min(1, Math.max(0, fade / leaving.start)) : 1;
    for (let i = 0; i < points.length; i++) {
      const p = placed[i];
      placeAt(shape, i, p);
      if (leaving) {
        if (leaving.kept[i]) p.dim = 0;
        else {
          placeAt(leaving.to as L, leaving.target[i], toward);
          lerpPlaced(p, toward, 1 - keep);
          Object.assign(p, toward);
          p.dim *= keep;
        }
      }
      // Tilt toward the viewer, so the top of the orb shows.
      const { y, z } = p;
      p.y = y * cosT - z * sinT;
      p.z = y * sinT + z * cosT;
    }
    order.sort((i, j) => placed[i].z - placed[j].z);

    const alpha = v.alpha;
    for (const i of order) {
      const p = placed[i];
      if (p.dim <= 0) continue;
      const depth = Math.min(1, Math.max(0, (p.z + 1) / 2)); // 0 = back, 1 = front
      const r = (dotSize / 2) * (BACK_SCALE + (1 - BACK_SCALE) * depth) * p.size;
      ctx.globalAlpha = alpha * (backOpacity + (1 - backOpacity) * depth) * p.dim;
      ctx.beginPath();
      ctx.arc(center + p.x * radius, center - p.y * radius, r, 0, Math.PI * 2);
      ctx.fill();
    }
  }
}

export function easeInOutCubic(t: number) {
  return t < 0.5 ? 4 * t * t * t : 1 - (-2 * t + 2) ** 3 / 2;
}

/**
 * Every way a dot sphere can move. Each motion turns its props into glide targets and runs a scene
 * over the shared globe geometry, so single loaders and the switchable DotGlobe draw the same thing.
 */

type GlobeFrame<K extends string> = Frame<unknown, K | GlobeKey, GlobeShape>;

/**
 * The orb's radius, the same for every motion. Where lift is in play (DotProcess, or DotGlobe whatever
 * animation it runs), it leaves room for a ring at the peak of its push, so switching animation never resizes the orb.
 */
export function radiusOf({ v, size }: GlobeFrame<never>) {
  const lift = Math.max(0, (v as Partial<Record<"lift", number>>).lift ?? 0);
  return (size / 2 - Math.max(0, v.dotSize)) / (1 + lift);
}

/** Gap (s) at which a spin turn is fully eased; smaller gaps blend toward a linear spin, 0 being linear. */
const SPIN_EASE_GAP = 0.2;

/**
 * Seconds (roughly) each target glides for when its prop changes, shared by DotGlobe and every single
 * sphere; unlisted keys (size, dot size, tilt, lift, depth, width, timing) take `SETTLE`. Color and opacity
 * fade faster, since nothing moves. Direction flips and animation switches blend one motion into the next.
 */
export const globeSettle = {
  red: FADE_SETTLE,
  green: FADE_SETTLE,
  blue: FADE_SETTLE,
  alpha: FADE_SETTLE,
  backOpacity: FADE_SETTLE,
  dir: BLEND_SETTLE,
  from: BLEND_SETTLE,
  mix_think: BLEND_SETTLE,
  mix_ponder: BLEND_SETTLE,
  mix_process: BLEND_SETTLE,
  mix_work: BLEND_SETTLE,
  mix_reason: BLEND_SETTLE,
  mix_read: BLEND_SETTLE,
  mix_transfer: BLEND_SETTLE,
  mix_search: BLEND_SETTLE,
  mix_compact: BLEND_SETTLE,
  mix_parallel: BLEND_SETTLE,
  down: BLEND_SETTLE,
};

/**
 * Which way a motion runs: left / right around the vertical axis (spin, cascade, sweep), or up / down (rise).
 * One type so DotGlobe can share a single `direction` prop; each motion reads the values it knows and
 * treats the rest as its default.
 */
type GlobeDirection = "left" | "right" | "up" | "down";

/** A loop of one move (`at` runs 0 to 1), then a rest (`rested` seconds), over and over. */
type MoveLoop = { at: number; rested: number };

/**
 * Runs `seconds` through a move-then-rest loop. Progress is kept rather than worked out from a cycle,
 * so changing the timing only changes the speed: a longer gap never jumps a move under way.
 * `moved` hears each stretch of progress, so a spin can add the turns up.
 */
export function runMoveLoop(loop: MoveLoop, seconds: number, length: number, gap: number, moved?: (_from: number, _to: number) => void) {
  // A frame can hold several short moves (a zero gap takes none at all); cap it so nothing spins.
  for (let guard = 0; guard < 16 && seconds > 0; guard++) {
    if (loop.at < 1) {
      const from = loop.at;
      const need = (1 - from) * length;
      loop.at = seconds < need ? from + seconds / length : 1;
      seconds -= Math.min(seconds, need);
      moved?.(from, loop.at);
    } else {
      const need = Math.max(0, gap - loop.rested);
      if (seconds < need) {
        loop.rested += seconds;
        seconds = 0;
      } else {
        seconds -= need;
        loop.at = loop.rested = 0;
      }
    }
  }
}

interface ThinkSettings {
  duration: number;
  gap: number;
  direction: GlobeDirection;
}

/** The whole orb spins on its vertical axis. */
export const thinkMotion = {
  targets(s: ThinkSettings) {
    return {
      duration: s.duration,
      gap: s.gap,
      // Spin velocity sign; flipping it slows the orb, stops it, and spins it back up the other way.
      dir: s.direction === "right" ? -1 : 1,
    };
  },
  scene(): Scene<unknown, "duration" | "gap" | "dir" | GlobeKey, GlobeShape> {
    // One turn, then a rest for `gap`; advanced by rate so pausing coasts to a stop.
    const loop: MoveLoop = { at: 0, rested: 0 };
    let angle = 0;

    return {
      advance(dt, { v }) {
        const gap = Math.max(0, v.gap);
        // With no gap the spin is linear so consecutive turns join seamlessly; a gap eases each turn in and out.
        // easeInOutCubic, not the stronger easeInOut: a whole turn at its peak already sweeps more than a dot
        // spacing a frame, and a faster middle strobes the lattice.
        const ease = Math.min(1, gap / SPIN_EASE_GAP);
        const turned = (x: number) => x + (easeInOutCubic(x) - x) * ease;
        runMoveLoop(loop, dt * v.rate, Math.max(0.05, v.duration), gap, (from, to) => {
          angle = (angle + (turned(to) - turned(from)) * Math.PI * 2 * v.dir) % (Math.PI * 2);
        });
      },
      draw(ctx, frame) {
        const sinA = Math.sin(angle);
        const cosA = Math.cos(angle);
        drawGlobe(ctx, frame, radiusOf(frame), () => ({ x, y, z }, out) => {
          // Spin around the vertical axis.
          out.x = x * cosA + z * sinA;
          out.y = y;
          out.z = -x * sinA + z * cosA;
        });
      },
    };
  },
};
