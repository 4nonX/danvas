// @vitest-environment jsdom
// AI redraw: the input-square placement, the cleaning of the model's SVG,
// the crop back to the image area, and the node mapping. The model call and
// the canvas render are exercised on a real server; here the pure steps are
// pinned so a redraw lands exactly over the image it replaces.

import { describe, expect, it } from "vitest";
import { PAD_GREY, REDRAW_SIZE, padRegion, parsePaint, prepareRedrawnSvg, redrawnSvgToNodes, sanitizeSvg } from "./redraw";

type Frame = { type: string; clip: boolean; size: { width: number; height: number }; children: Group[] };
type Group = { type: string; transform: { x: number; y: number; scaleX: number; scaleY: number }; children: { type: string }[] };

describe("padRegion", () => {
  it("fills the square with a square image", () => {
    expect(padRegion(300, 300)).toEqual({ x: 0, y: 0, width: REDRAW_SIZE, height: REDRAW_SIZE });
  });

  it("centres a wide image vertically with its long side filling the square", () => {
    const r = padRegion(400, 100);
    expect(r.width).toBe(REDRAW_SIZE);
    expect(r.height).toBe(512);
    expect(r.x).toBe(0);
    expect(r.y).toBe((REDRAW_SIZE - 512) / 2);
  });

  it("centres a tall image horizontally", () => {
    const r = padRegion(100, 300);
    expect(r.height).toBe(REDRAW_SIZE);
    expect(r.width).toBe(683);
    expect(r.x).toBe(Math.floor((REDRAW_SIZE - 683) / 2));
    expect(r.y).toBe(0);
  });

  it("keeps an extreme aspect ratio at least one pixel thick", () => {
    const r = padRegion(10000, 1);
    expect(r.height).toBe(1);
    expect(r.width).toBe(REDRAW_SIZE);
  });
});

describe("parsePaint", () => {
  it("reads the forms a model writes", () => {
    expect(parsePaint("#7f7f7f")).toEqual([127, 127, 127]);
    expect(parsePaint("#888")).toEqual([136, 136, 136]);
    expect(parsePaint("#7F7F7FFF")).toEqual([127, 127, 127]);
    expect(parsePaint("rgb(127, 127, 127)")).toEqual([127, 127, 127]);
    expect(parsePaint("rgba(10 20 30 / 0.5)")).toEqual([10, 20, 30]);
    expect(parsePaint(" Grey ")).toEqual([128, 128, 128]);
    expect(parsePaint("url(#g)")).toBeNull();
    expect(parsePaint(null)).toBeNull();
  });
});

function parse(svg: string): Element {
  return new DOMParser().parseFromString(svg, "image/svg+xml").documentElement;
}

describe("sanitizeSvg", () => {
  it("drops code, embedded documents, external references and event attributes", () => {
    const root = parse(`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" onload="alert(1)">
      <script>alert(2)</script>
      <foreignObject><div xmlns="http://www.w3.org/1999/xhtml">x</div></foreignObject>
      <image href="https://example.com/x.png" width="10" height="10"/>
      <style>@import url(https://example.com/a.css); .a { fill: url(https://example.com/p.svg#p) } .b { fill: url(#g) }</style>
      <linearGradient id="g"><stop offset="0" stop-color="#f00"/></linearGradient>
      <rect class="b" width="5" height="5" onclick="alert(3)" fill="url(#g)"/>
      <use href="#g"/>
      <use xlink:href="https://example.com/sprite.svg#a"/>
      <a href="javascript:alert(4)"><circle r="2" style="fill: url('https://example.com/p')"/></a>
    </svg>`);
    sanitizeSvg(root);
    const out = new XMLSerializer().serializeToString(root);
    expect(out).not.toMatch(/script|foreignObject|<image|onload|onclick|alert|@import|example\.com|javascript/i);
    // Internal references stay: gradients by id, <use> of a local element.
    expect(out).toContain('fill="url(#g)"');
    expect(out).toContain('href="#g"');
    expect(out).toContain("url(#g)");
  });
});

describe("prepareRedrawnSvg", () => {
  const model = (bg: string, extra = "") =>
    `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 2048 2048">${bg}<rect x="0" y="512" width="2048" height="1024" fill="#ffffff"/><circle cx="1024" cy="1024" r="300" fill="#e11d48"/>${extra}</svg>`;

  it("crops the viewBox to the image area on the input square", () => {
    const region = padRegion(400, 200); // 2048 x 1024 at y 512
    const p = prepareRedrawnSvg(model(""), region);
    expect(p.box).toEqual({ x: 0, y: 512, w: 2048, h: 1024 });
    const root = parse(p.svg);
    expect(root.getAttribute("viewBox")).toBe("0 512 2048 1024");
    expect(root.getAttribute("width")).toBe("2048");
    expect(root.getAttribute("height")).toBe("1024");
    expect(root.getAttribute("preserveAspectRatio")).toBe("none");
  });

  it("maps the region into the model's own user space when it is not 2048 units", () => {
    const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="10 20 1024 1024"><rect width="5" height="5"/></svg>`;
    const p = prepareRedrawnSvg(svg, padRegion(100, 400)); // 512 x 2048 at x 768
    expect(p.box).toEqual({ x: 10 + 768 / 2, y: 20, w: 256, h: 1024 });
  });

  it("removes the padding-grey background however the model wrote it", () => {
    const grey = `rgb(${PAD_GREY},${PAD_GREY},${PAD_GREY})`;
    for (const bg of [
      `<rect width="2048" height="2048" fill="#7f7f7f"/>`,
      `<rect x="0" y="0" width="100%" height="100%" fill="${grey}"/>`,
      `<rect width="2050" height="2048" style="fill:#808080"/>`,
      `<g><rect width="2048" height="2048" fill="gray"/></g>`,
      `<defs><linearGradient id="g"/></defs><g><g><rect width="2048" height="2048" fill="#7f7f7f"/></g></g>`,
    ]) {
      const p = prepareRedrawnSvg(model(bg), padRegion(400, 200));
      expect(p.svg, bg).not.toMatch(/7f7f7f|808080|rgb\(127|"gray"/);
      expect(p.svg).toContain("#e11d48");
    }
  });

  it("keeps grey shapes that are part of the drawing", () => {
    for (const keep of [
      `<rect width="2048" height="2048" fill="#555555"/>`, // a dark grey background is artwork
      `<rect width="800" height="800" fill="#7f7f7f"/>`, // a grey shape that does not cover the square
      `<rect width="2048" height="2048" fill="#7f7f7f" transform="rotate(10)"/>`,
    ]) {
      const p = prepareRedrawnSvg(model(keep), padRegion(400, 200));
      expect(p.svg.match(/<rect/g)?.length, keep).toBe(2);
    }
    // A full grey rectangle painted over the artwork is the artwork's.
    const over = prepareRedrawnSvg(model("", `<rect width="2048" height="2048" fill="#7f7f7f" opacity="0.2"/>`), padRegion(400, 200));
    expect(over.svg.match(/<rect/g)?.length).toBe(2);
  });

  it("rejects a reply that is not SVG", () => {
    expect(() => prepareRedrawnSvg("<html><body/></html>", padRegion(1, 1))).toThrow(/not a readable SVG/i);
    expect(() => prepareRedrawnSvg("<svg><g></svg>", padRegion(1, 1))).toThrow(/not a readable SVG/i);
  });
});

describe("redrawnSvgToNodes", () => {
  it("places the drawing over the image box inside a clipping frame", () => {
    const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 2048 2048">
      <rect x="0" y="512" width="2048" height="1024" fill="#ffffff"/>
      <circle cx="1024" cy="1024" r="300" fill="#e11d48"/>
    </svg>`;
    const p = prepareRedrawnSvg(svg, padRegion(400, 200));
    const { nodes, shapes } = redrawnSvgToNodes(p, 400, 200);
    expect(shapes).toBe(2);
    expect(nodes).toHaveLength(1);
    const frame = nodes[0] as unknown as Frame;
    expect(frame.type).toBe("frame");
    expect(frame.clip).toBe(true);
    expect(frame.size).toEqual({ width: 400, height: 200 });
    const group = frame.children[0];
    expect(group.type).toBe("group");
    // 2048 user units across 400 node units; the crop's top (y 512) at 0.
    expect(group.transform.scaleX).toBeCloseTo(400 / 2048);
    expect(group.transform.scaleY).toBeCloseTo(200 / 1024);
    expect(group.transform.x).toBeCloseTo(0);
    expect(group.transform.y).toBeCloseTo(-512 * (200 / 1024));
    expect(group.children).toHaveLength(2);
  });

  it("returns nothing for an empty drawing", () => {
    const p = prepareRedrawnSvg(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 2048 2048"><rect width="2048" height="2048" fill="#7f7f7f"/></svg>`, padRegion(10, 10));
    expect(redrawnSvgToNodes(p, 10, 10)).toEqual({ nodes: [], shapes: 0 });
  });
});
