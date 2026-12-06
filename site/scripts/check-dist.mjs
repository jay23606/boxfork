// Checks the built site in dist/ and fails the build on a problem:
// - a link or a source on the site that goes to no page or file, or to an anchor that the page does not have;
// - a Mermaid diagram that shows as code, because it was not rendered.
import { readFileSync, readdirSync, statSync, existsSync } from "node:fs";
import { join, dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const dist = resolve(dirname(fileURLToPath(import.meta.url)), "..", "dist");

function walk(dir) {
  return readdirSync(dir).flatMap((n) => {
    const p = join(dir, n);
    return statSync(p).isDirectory() ? walk(p) : [p];
  });
}

const pages = walk(dist).filter((p) => p.endsWith(".html"));
const ids = new Map();
function idsOf(file) {
  if (!ids.has(file)) {
    const html = readFileSync(file, "utf8");
    ids.set(file, new Set([...html.matchAll(/\sid="([^"]+)"/g)].map((m) => m[1])));
  }
  return ids.get(file);
}

function target(path) {
  const p = decodeURIComponent(path);
  const candidates = p.endsWith("/") ? [join(dist, p, "index.html")] : [join(dist, p), join(dist, p, "index.html"), join(dist, p + ".html")];
  return candidates.find((c) => existsSync(c) && statSync(c).isFile());
}

const problems = [];
const DIAGRAM = /^\s*(flowchart|graph\s+(TD|TB|BT|LR|RL)|sequenceDiagram|stateDiagram|classDiagram|erDiagram|gantt|pie|journey)\b/;
let links = 0;

for (const file of pages) {
  const html = readFileSync(file, "utf8");
  const page = "/" + file.slice(dist.length + 1).replace(/index\.html$/, "");

  for (const m of html.matchAll(/\s(?:href|src|poster)="([^"]*)"/g)) {
    const url = m[1].replace(/&amp;/g, "&");
    if (!url.startsWith("/") || url.startsWith("//")) {
      if (url.startsWith("#") && url.length > 1 && !idsOf(file).has(decodeURIComponent(url.slice(1)))) {
        problems.push(`${page}: no anchor ${url}`);
      }
      continue;
    }
    links++;
    const [pathq, hash] = url.split("#");
    const path = pathq.split("?")[0];
    const t = target(path);
    if (!t) {
      problems.push(`${page}: broken link ${url}`);
      continue;
    }
    if (hash && t.endsWith(".html") && !idsOf(t).has(decodeURIComponent(hash))) {
      problems.push(`${page}: no anchor #${hash} in ${path}`);
    }
  }

  if (/data-language="mermaid"/.test(html)) problems.push(`${page}: a mermaid code block was not rendered`);
  for (const m of html.matchAll(/<pre[^>]*>([\s\S]*?)<\/pre>/g)) {
    const text = m[1].replace(/<div class="ec-line">/g, "\n").replace(/<[^>]+>/g, "").replace(/&gt;/g, ">").replace(/&lt;/g, "<");
    if (DIAGRAM.test(text)) problems.push(`${page}: a diagram shows as code: ${text.trim().split("\n")[0]}`);
  }
}

if (problems.length) {
  console.error(problems.join("\n"));
  console.error(`check-dist: ${problems.length} problem(s) in ${pages.length} pages`);
  process.exit(1);
}
console.log(`check-dist: ${pages.length} pages, ${links} links on the site, no broken link, no diagram as code`);
