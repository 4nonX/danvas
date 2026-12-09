// AI redraw: the Vectorize panel's second method, for servers whose operator
// runs an image-to-SVG model (VECTORIZER_URL; see backend/internal/vectorizer).
//
// Tracing (trace.ts) outlines colour regions, so it is faithful but gives
// stacked colour blobs. A redraw asks a model to draw the image again as
// separate shapes, which suits logos, charts and diagrams better, but the
// model can also get details wrong: the panel shows the result for review
// before anything replaces the image.
//
// The pipeline:
//  1. Render the node exactly as it shows (crop, fit, mask, adjustments)
//     through the regular engine, and place it on the model's 2048 x 2048
//     input square the way the model's reference preprocessing does: scaled
//     to fit and centred, white under transparency, mid grey around it.
//  2. Run the redraw as a server job and poll it.
//  3. Clean the returned SVG (no scripts, external references or event
//     attributes; the grey padding background removed), crop its viewBox to
//     the image area, and convert it to editable nodes inside a clipping frame
//     the size of the image node.

import type { DesignFile, Node } from "@hc/schema";
import type { AiVectorizeProgress, AiVectorizeResult } from "@hc/sdk";
import { createScene, renderScene, type CanvasLike, type Viewport } from "@hc/engine";
import { imageAssets } from "@/lib/assetProvider";
import { CodedError } from "@/lib/errors";
import { tr } from "@/lib/i18n";
import { oc } from "@/lib/sdk";
import { flattenSvgToNodes, prepareSvgFonts } from "@/lib/svgFlatten";
import { singleNodeDoc, svgBox } from "./index";

/** The model's input square, in pixels. */
export const REDRAW_SIZE = 2048;
/** Grey of the padding around the image (the reference preprocessing's). */
export const PAD_GREY = 127;
/** Largest data URL sent: about 11 MB of image, under the server's 12 MB. */
export const MAX_IMAGE_CHARS = 15_000_000;
/** How often the running job is polled. */
const POLL_MS = 1000;

/** A rectangle in REDRAW_SIZE pixels. */
export interface Region {
  x: number;
  y: number;
  width: number;
  height: number;
}

/** Where a w x h image lands on the input square: scaled so its long side
 *  fills it, centred. */
export function padRegion(w: number, h: number): Region {
  const s = REDRAW_SIZE / Math.max(w, h, 1e-6);
  const width = Math.min(REDRAW_SIZE, Math.max(1, Math.round(w * s)));
  const height = Math.min(REDRAW_SIZE, Math.max(1, Math.round(h * s)));
  return { x: Math.floor((REDRAW_SIZE - width) / 2), y: Math.floor((REDRAW_SIZE - height) / 2), width, height };
}

/** Render the image node onto the input square and encode it: PNG, or a
 *  high-quality JPEG when the PNG would exceed MAX_IMAGE_CHARS. */
export function renderRedrawInput(doc: DesignFile, node: Node): { image: string; region: Region } {
  const w = node.size.width, h = node.size.height;
  const region = padRegion(w, h);
  // The engine clears its target, so the node renders on its own canvas and
  // is then composited over white onto the padded square.
  const art = document.createElement("canvas");
  art.width = region.width;
  art.height = region.height;
  const actx = art.getContext("2d");
  if (!actx) throw new CodedError("errors.canvas_unavailable", "Canvas is unavailable in this browser.");
  actx.imageSmoothingQuality = "high";
  const vp: Viewport = { zoom: region.width / w, panX: 0, panY: 0, dpr: 1, width: region.width, height: region.height };
  renderScene(createScene(singleNodeDoc(doc, node), 0), actx as unknown as CanvasLike, vp, { assets: imageAssets, skipBackground: true });

  const sq = document.createElement("canvas");
  sq.width = sq.height = REDRAW_SIZE;
  const ctx = sq.getContext("2d");
  if (!ctx) throw new CodedError("errors.canvas_unavailable", "Canvas is unavailable in this browser.");
  ctx.fillStyle = `rgb(${PAD_GREY},${PAD_GREY},${PAD_GREY})`;
  ctx.fillRect(0, 0, REDRAW_SIZE, REDRAW_SIZE);
  ctx.fillStyle = "#fff";
  ctx.fillRect(region.x, region.y, region.width, region.height);
  ctx.drawImage(art, region.x, region.y);
  let image = sq.toDataURL("image/png");
  if (image.length > MAX_IMAGE_CHARS) image = sq.toDataURL("image/jpeg", 0.95);
  return { image, region };
}

/** Elements dropped from the model's SVG: anything that runs code, embeds
 *  another document or fetches from elsewhere. */
const DROP = new Set(["script", "foreignobject", "iframe", "object", "embed", "image", "audio", "video", "animate", "animatemotion", "animatetransform", "set", "discard"]);

/** Remove what must not reach the DOM or the design from a parsed SVG:
 *  dropped elements, event attributes, and links that leave the document. */
export function sanitizeSvg(root: Element): void {
  for (const el of Array.from(root.querySelectorAll("*"))) {
    if (DROP.has(el.localName.toLowerCase())) {
      el.remove();
      continue;
    }
    for (const attr of Array.from(el.attributes)) {
      const name = attr.name.toLowerCase();
      const local = attr.localName.toLowerCase();
      if (name.startsWith("on")) el.removeAttribute(attr.name);
      else if (local === "href" && !attr.value.trim().startsWith("#")) el.removeAttributeNode(attr);
      else if (/url\(\s*['"]?\s*(?!#)/i.test(attr.value)) el.removeAttributeNode(attr);
    }
    if (el.localName.toLowerCase() === "style") {
      el.textContent = (el.textContent ?? "").replace(/@import[^;]*;?/gi, "").replace(/url\(\s*['"]?\s*(?!#)[^)]*\)/gi, "none");
    }
  }
  for (const attr of Array.from(root.attributes)) {
    if (attr.name.toLowerCase().startsWith("on")) root.removeAttribute(attr.name);
  }
}

/** Parse a CSS colour as written by the model (hex, rgb(), grey names) into
 *  RGB, or null for anything else. */
export function parsePaint(v: string | null | undefined): [number, number, number] | null {
  if (!v) return null;
  const s = v.trim().toLowerCase();
  if (s === "gray" || s === "grey") return [128, 128, 128];
  let m = /^#([0-9a-f]{3})$/.exec(s);
  if (m) return [0, 1, 2].map((i) => parseInt(m![1][i] + m![1][i], 16)) as [number, number, number];
  m = /^#([0-9a-f]{6})(?:[0-9a-f]{2})?$/.exec(s);
  if (m) return [0, 2, 4].map((i) => parseInt(m![1].slice(i, i + 2), 16)) as [number, number, number];
  m = /^rgba?\(\s*([\d.]+)\s*[, ]\s*([\d.]+)\s*[, ]\s*([\d.]+)/.exec(s);
  if (m) return [Number(m[1]), Number(m[2]), Number(m[3])];
  return null;
}

function isPaddingGrey(rgb: [number, number, number] | null): boolean {
  if (!rgb) return false;
  return rgb.every((c) => Math.abs(c - PAD_GREY) <= 12) && Math.max(...rgb) - Math.min(...rgb) <= 6;
}

function paintOf(el: Element): string | null {
  const style = /(?:^|;)\s*fill\s*:\s*([^;]+)/i.exec(el.getAttribute("style") ?? "")?.[1];
  return style ?? el.getAttribute("fill");
}

/** Whether the element is a rectangle filling the whole box in the padding
 *  grey: the model's drawing of the input square's background. */
function isPaddingBackground(el: Element, box: { x: number; y: number; w: number; h: number }): boolean {
  if (el.localName.toLowerCase() !== "rect" || el.hasAttribute("transform")) return false;
  if (!isPaddingGrey(parsePaint(paintOf(el)))) return false;
  const num = (a: string, def: number) => {
    const raw = el.getAttribute(a);
    if (raw == null) return def;
    const v = raw.trim().endsWith("%") ? (parseFloat(raw) / 100) * (a === "x" || a === "width" ? box.w : box.h) : parseFloat(raw);
    return Number.isFinite(v) ? v : NaN;
  };
  const x = num("x", 0), y = num("y", 0), w = num("width", NaN), h = num("height", NaN);
  const tol = 0.01;
  return x <= box.x + box.w * tol && y <= box.y + box.h * tol && x + w >= box.x + box.w * (1 - tol) && y + h >= box.y + box.h * (1 - tol);
}

/** Elements that paint nothing themselves (skipped when looking for the
 *  first painted one). */
const NOT_PAINTED = new Set(["defs", "style", "title", "desc", "metadata", "lineargradient", "radialgradient", "clippath", "mask", "pattern", "filter", "symbol", "marker"]);

/** The cleaned redraw, cropped to the image area. `box` is the image area in
 *  the SVG's user units (its new viewBox). */
export interface PreparedRedraw {
  svg: string;
  box: { x: number; y: number; w: number; h: number };
}

/** Clean the model's SVG and crop it to where the image sat on the input
 *  square. Throws when the reply is not a readable SVG. */
export function prepareRedrawnSvg(svgText: string, region: Region): PreparedRedraw {
  const parsed = new DOMParser().parseFromString(svgText, "image/svg+xml");
  const root = parsed.documentElement;
  if (!root || root.localName.toLowerCase() !== "svg" || parsed.getElementsByTagName("parsererror").length) {
    throw new CodedError("errors.redraw_unreadable", "The redrawn image is not a readable SVG.");
  }
  sanitizeSvg(root);
  const full = svgBox(svgText) ?? { x: 0, y: 0, w: REDRAW_SIZE, h: REDRAW_SIZE };
  // The model draws in its own user space; map the input square onto it.
  const kx = full.w / REDRAW_SIZE, ky = full.h / REDRAW_SIZE;
  const box = { x: full.x + region.x * kx, y: full.y + region.y * ky, w: region.width * kx, h: region.height * ky };

  // The background the model may draw for the whole square is the first
  // thing it paints: at the top level, or first inside leading untransformed
  // groups. Anything painted later lies over the artwork and is kept.
  let scope: Element = root;
  for (let depth = 0; depth < 4; depth++) {
    const first = Array.from(scope.children).find((el) => !NOT_PAINTED.has(el.localName.toLowerCase()));
    if (!first) break;
    if (isPaddingBackground(first, full)) {
      first.remove();
      break;
    }
    if (first.localName.toLowerCase() !== "g" || first.hasAttribute("transform")) break;
    scope = first;
  }

  const fmt = (n: number) => String(Math.round(n * 1000) / 1000);
  root.setAttribute("viewBox", [box.x, box.y, box.w, box.h].map(fmt).join(" "));
  root.setAttribute("width", fmt(box.w));
  root.setAttribute("height", fmt(box.h));
  root.setAttribute("preserveAspectRatio", "none");
  if (!root.getAttribute("xmlns")) root.setAttribute("xmlns", "http://www.w3.org/2000/svg");
  return { svg: new XMLSerializer().serializeToString(root), box };
}

/** Convert a prepared redraw into nodes for a w x h image node: its shapes,
 *  mapped from the viewBox onto the node box, in a frame that clips anything
 *  the model drew past the image's edges. */
export function redrawnSvgToNodes(prepared: PreparedRedraw, w: number, h: number): { nodes: Node[]; shapes: number } {
  const { nodes } = flattenSvgToNodes(prepared.svg, { fallbackFill: true });
  const { box } = prepared;
  const kx = w / box.w, ky = h / box.h;
  const inner = {
    type: "group",
    id: crypto.randomUUID(),
    name: tr("editor.vector"),
    transform: { x: -box.x * kx, y: -box.y * ky, scaleX: kx, scaleY: ky, rotation: 0 },
    size: { width: box.w, height: box.h },
    opacity: 1,
    children: nodes,
  } as unknown as Node;
  const frame = {
    type: "frame",
    id: crypto.randomUUID(),
    name: tr("editor.vectorize_redraw"),
    clip: true,
    transform: { x: 0, y: 0, scaleX: 1, scaleY: 1, rotation: 0 },
    size: { width: w, height: h },
    opacity: 1,
    children: [inner],
  } as unknown as Node;
  return { nodes: nodes.length ? [frame] : [], shapes: nodes.length };
}

/** Progress of a running redraw, for the panel. */
export type RedrawProgress = { stage: "sending" } | { stage: "queued" } | { stage: "drawing"; received: number };

export interface RedrawResult {
  nodes: Node[];
  shapes: number;
  /** The cleaned, cropped drawing as a data URL, for the preview. */
  previewUrl: string;
}

/** Redraw an image node on the server's model. Resolves null when
 *  `cancelled()` turns true while waiting (the server finishes the job
 *  regardless; its result is dropped). */
export async function redrawImageNode(
  workspaceId: string,
  doc: DesignFile,
  node: Node,
  opts: { photo: boolean },
  onProgress?: (p: RedrawProgress) => void,
  cancelled: () => boolean = () => false,
): Promise<RedrawResult | null> {
  onProgress?.({ stage: "sending" });
  const { image, region } = renderRedrawInput(doc, node);
  const { jobId } = await oc.aiVectorize({ workspaceId, image, photo: opts.photo });
  let svg: string | null = null;
  while (svg == null) {
    await new Promise((r) => setTimeout(r, POLL_MS));
    if (cancelled()) return null;
    const job = await oc.getJob<AiVectorizeResult | AiVectorizeProgress>(jobId);
    if (job.status === "completed") svg = (job.result as AiVectorizeResult | undefined)?.svg ?? "";
    else if (job.status === "failed") {
      // The server's reason is specific (cut off, too large, unreachable);
      // without one, the generic coded message.
      if (job.error) throw new Error(job.error);
      throw new CodedError("errors.redraw_failed", "The image could not be redrawn.");
    }
    else {
      const p = job.result as AiVectorizeProgress | undefined;
      if (p?.stage === "queued") onProgress?.({ stage: "queued" });
      else if (p?.stage === "drawing") onProgress?.({ stage: "drawing", received: p.received ?? 0 });
    }
  }
  if (cancelled()) return null;
  const prepared = prepareRedrawnSvg(svg, region);
  await prepareSvgFonts(prepared.svg);
  if (cancelled()) return null;
  const { nodes, shapes } = redrawnSvgToNodes(prepared, node.size.width, node.size.height);
  return { nodes, shapes, previewUrl: `data:image/svg+xml;charset=utf-8,${encodeURIComponent(prepared.svg)}` };
}

let available: Promise<boolean> | null = null;

/** Whether this server offers AI redraw, asked once per page load. */
export function vectorizerAvailable(): Promise<boolean> {
  available ??= oc.aiVectorizeStatus().then((r) => !!r.available).catch(() => {
    available = null; // ask again next time; a failed request is not an answer
    return false;
  });
  return available;
}
