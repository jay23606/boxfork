// Renders the ```mermaid blocks of docs/ into SVG at build time, so the site needs no script and no request for them.
//
// Each diagram is kept in src/mermaid/<hash>.svg, and the hash covers the source and the theme below.
// A build reads a kept SVG and starts a browser only for a diagram that changed.
// The browser is Chromium through Playwright: BOXFORK_CHROME, or Google Chrome, or the browser of Playwright.
// With BOXFORK_MERMAID_CACHE_ONLY set, as in CI, a diagram that is not kept stops the build and no browser starts.
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, readdirSync, writeFileSync, renameSync } from "node:fs";
import { join } from "node:path";

// Light colours. The site maps them to CSS variables, so that the same SVG works in the dark theme.
// Each colour here must be unique, because the map below finds it by its value.
const C = {
  ink: "#141414", // lines and text
  fill: "#fffdf8", // boxes
  group: "#f1ebdf", // subgraphs, notes
  soft: "#e4d8c3", // second fills, activations
  accent: "#ff5a1f", // one accent
};
const VARS = {
  [C.ink]: "var(--bf-dg-ink)",
  [C.fill]: "var(--bf-dg-fill)",
  [C.group]: "var(--bf-dg-group)",
  [C.soft]: "var(--bf-dg-soft)",
  [C.accent]: "var(--bf-dg-accent)",
};

export const mermaidConfig = {
  theme: "base",
  fontFamily: "Inter Variable, Inter, ui-sans-serif, system-ui, sans-serif",
  flowchart: { htmlLabels: false, curve: "basis", padding: 12 },
  sequence: { useMaxWidth: true, mirrorActors: false },
  state: { useMaxWidth: true },
  themeVariables: {
    darkMode: false,
    background: "transparent",
    fontFamily: "Inter Variable, Inter, ui-sans-serif, system-ui, sans-serif",
    fontSize: "15px",
    primaryColor: C.fill,
    primaryBorderColor: C.ink,
    primaryTextColor: C.ink,
    secondaryColor: C.group,
    secondaryBorderColor: C.ink,
    secondaryTextColor: C.ink,
    tertiaryColor: C.group,
    tertiaryBorderColor: C.ink,
    tertiaryTextColor: C.ink,
    lineColor: C.ink,
    textColor: C.ink,
    mainBkg: C.fill,
    nodeBorder: C.ink,
    nodeTextColor: C.ink,
    clusterBkg: C.group,
    clusterBorder: C.ink,
    titleColor: C.ink,
    edgeLabelBackground: C.fill,
    actorBkg: C.fill,
    actorBorder: C.ink,
    actorTextColor: C.ink,
    actorLineColor: C.ink,
    signalColor: C.ink,
    signalTextColor: C.ink,
    labelBoxBkgColor: C.fill,
    labelBoxBorderColor: C.ink,
    labelTextColor: C.ink,
    loopTextColor: C.ink,
    noteBkgColor: C.group,
    noteBorderColor: C.ink,
    noteTextColor: C.ink,
    activationBkgColor: C.soft,
    activationBorderColor: C.ink,
    sequenceNumberColor: C.fill,
    stateBkg: C.fill,
    stateBorder: C.ink,
    altBackground: C.group,
    compositeBackground: C.group,
    compositeTitleBackground: C.group,
    compositeBorder: C.ink,
    innerEndBackground: C.ink,
    specialStateColor: C.ink,
    transitionColor: C.ink,
    transitionLabelColor: C.ink,
    stateLabelColor: C.ink,
    errorBkgColor: C.soft,
    errorTextColor: C.ink,
  },
};

const version = "7"; // change it to render all diagrams again
const cacheDir = new URL("../src/mermaid/", import.meta.url).pathname;

function keyOf(source) {
  return createHash("sha256").update(version + JSON.stringify(mermaidConfig) + source).digest("hex").slice(0, 16);
}

// Map the light colours to CSS variables, in attributes and in the <style> of the SVG.
function themable(svg) {
  let out = svg;
  for (const [hex, v] of Object.entries(VARS)) {
    out = out.replace(new RegExp(hex, "gi"), v);
  }
  // The renderer writes black and white for some marks. Give them the theme colours too.
  out = out
    .replace(/(fill|stroke|color)(:|=")\s*(#000000|#000|black)\b/gi, (m, p, s) => p + s + "var(--bf-dg-ink)")
    .replace(/(fill|stroke)(:|=")\s*(#ffffff|#fff|white)\b/gi, (m, p, s) => p + s + "var(--bf-dg-fill)");
  // Default marks of the renderer that the theme does not reach.
  out = out
    .replace(/(fill|stroke)(:|=")\s*(#666|#666666|#999|#999999)\b/gi, (m, p, s) => p + s + "var(--bf-dg-ink)")
    .replace(/(fill|stroke)(:|=")\s*(#eaeaea|#e0e0e0|#edf2ae)\b/gi, (m, p, s) => p + s + "var(--bf-dg-group)")
    .replace(/filter:\s*drop-shadow\([^;}]*?\)\)?/g, "filter:none")
    .replace(/box-shadow:[^;}]*/g, "box-shadow:none")
    .replace(/rgba\(255, ?253, ?248, ?0?\.5\)/g, "var(--bf-dg-fill)")
    .replace(/ filter="url\([^)]*drop-shadow\)"/g, "");
  // One line: a blank line in raw HTML ends the HTML block in Markdown.
  return out.replace(/\r?\n\s*/g, " ");
}

// Returns the SVG of each source, in the same order. It renders only the sources that are not in the cache.
export async function renderMermaid(sources) {
  mkdirSync(cacheDir, { recursive: true });
  const keys = sources.map(keyOf);
  const missing = [...new Set(keys.map((k, i) => (existsSync(join(cacheDir, k + ".svg")) ? null : i)).filter((i) => i !== null))];
  if (missing.length && process.env.BOXFORK_MERMAID_CACHE_ONLY) {
    const list = missing.map((i) => `  src/mermaid/${keys[i]}.svg, for:\n${sources[i]}`).join("\n");
    throw new Error(
      `mermaid: ${missing.length} diagram(s) changed and BOXFORK_MERMAID_CACHE_ONLY forbids a browser here.\n` +
        `Run "npm run build" in site/ on a computer with Chrome and commit the new files in site/src/mermaid/:\n${list}`,
    );
  }
  if (missing.length) {
    const { createMermaidRenderer } = await import("mermaid-isomorphic");
    const candidates = [process.env.BOXFORK_CHROME, "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/usr/bin/google-chrome", "/usr/bin/chromium"];
    const executablePath = candidates.find((p) => p && existsSync(p));
    const render = createMermaidRenderer({ launchOptions: executablePath ? { executablePath } : {} });
    const opts = { mermaidConfig, prefix: "bfm", css: new URL("../node_modules/@fontsource-variable/inter/index.css", import.meta.url) };
    const results = await render(missing.map((i) => sources[i]), opts);
    results.forEach((r, j) => {
      const i = missing[j];
      if (r.status !== "fulfilled") throw new Error(`mermaid: diagram ${keys[i]} did not render: ${r.reason}\n${sources[i]}`);
      const best = r.value;
      // Each diagram needs its own id, because the <style> in the SVG uses it.
      const svg = best.svg.replace(new RegExp(best.id + "(?![0-9])", "g"), "bfm-" + keys[i]);
      writeFileSync(join(cacheDir, keys[i] + ".svg"), themable(svg) + "\n");
    });
    console.log(`mermaid: rendered ${missing.length} diagram(s)`);
  }
  return keys.map((k) => readFileSync(join(cacheDir, k + ".svg"), "utf8").trim());
}

// Moves the SVG files that no page uses to a directory outside the site.
export function pruneMermaid(used, asideDir) {
  if (!existsSync(cacheDir)) return 0;
  let n = 0;
  for (const f of readdirSync(cacheDir)) {
    if (f.endsWith(".svg") && !used.has(f.slice(0, -4))) {
      if (asideDir) {
        mkdirSync(asideDir, { recursive: true });
        renameSync(join(cacheDir, f), join(asideDir, f));
      }
      n++;
    }
  }
  return n;
}

export { keyOf as mermaidKey };

// The natural width of a rendered diagram, in px.
export function naturalWidth(svg) {
  const m = svg.match(/max-width:\s*([0-9.]+)px/);
  return m ? Math.round(Number(m[1])) : 0;
}

// A copy of a diagram that a browser can open alone: the light colours, on paper.
export function standalone(svg) {
  const light = { "--bf-dg-ink": C.ink, "--bf-dg-fill": C.fill, "--bf-dg-group": C.group, "--bf-dg-soft": C.soft, "--bf-dg-accent": C.accent };
  let out = svg.replace(/var\((--bf-dg-[a-z]+)\)/g, (m, v) => light[v] || m);
  return out.replace(/(<svg[^>]*?style=")/, "$1background:#f7f3ec;");
}
