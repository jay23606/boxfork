// Copies the pages of ../docs into src/content/docs, so that docs/ stays the one source.
// It takes the title from the first "# " line and changes relative links into site or GitHub links.
// It renders each ```mermaid block into an SVG figure (see mermaid.mjs).
// The pages that are written for the site only (KEEP) stay as they are.
import { readFileSync, writeFileSync, mkdirSync, readdirSync, statSync, rmSync, existsSync } from "node:fs";
import { join, dirname, relative, posix, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { renderMermaid, pruneMermaid, mermaidKey, naturalWidth, standalone } from "./mermaid.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const repo = resolve(here, "..", "..");
const src = join(repo, "docs");
const out = resolve(here, "..", "src", "content", "docs");
const diagramsOut = resolve(here, "..", "public", "diagrams"); // made by this script; not in git
const blob = "https://github.com/mvplab-ai/boxfork/blob/main/";
const skip = new Set(["README.md"]);
// Site pages: written in site/, not copied from docs/. Keep this list equal to site/.gitignore.
const KEEP = new Set(["index.mdx", "start", "concepts", "use", "deploy"]);

function walk(dir) {
  return readdirSync(dir).flatMap((n) => {
    const p = join(dir, n);
    return statSync(p).isDirectory() ? walk(p) : n.endsWith(".md") ? [p] : [];
  });
}

function slugOf(rel) {
  return rel.replace(/\.md$/, "").toLowerCase();
}

function rewrite(target, fileRel) {
  if (/^(https?:|mailto:|#)/.test(target)) return target;
  const [path, hash] = target.split("#");
  const abs = posix.normalize(posix.join(posix.dirname("docs/" + fileRel), path));
  if (abs.startsWith("docs/") && abs.endsWith(".md")) {
    const rel = abs.slice(5);
    if (rel === "README.md") return "/";
    return "/" + slugOf(rel) + "/" + (hash ? "#" + hash : "");
  }
  if (abs === "ROADMAP.md") return "/roadmap/" + (hash ? "#" + hash : "");
  return blob + abs + (hash ? "#" + hash : "");
}

const MERMAID = /^([ \t]*)```mermaid[ \t]*\n([\s\S]*?)^\1```[ \t]*$/gm;
const KIND = { sequenceDiagram: "Sequence diagram", flowchart: "Flow diagram", graph: "Flow diagram", stateDiagram: "State diagram", "stateDiagram-v2": "State diagram" };

function escapeAttr(s) {
  return s.replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;");
}

// A short name for a diagram: its kind and the heading above it.
function labelOf(text, index, source, title) {
  const kind = KIND[source.trim().split(/\s/)[0]] || "Diagram";
  const before = text.slice(0, index).split("\n").reverse().find((l) => /^#{2,6} /.test(l));
  const heading = (before ? before.replace(/^#+ /, "") : title).replace(/[`*_[\]]/g, "").replace(/\(.*?\)/g, "").trim();
  return `${kind}: ${heading}`;
}

for (const entry of readdirSync(out)) {
  if (!KEEP.has(entry)) rmSync(join(out, entry), { recursive: true, force: true });
}

// The pages of docs/, and one extra page: the roadmap from the root of the repository.
const pages = walk(src)
  .map((file) => ({ rel: relative(src, file).split("\\").join("/"), file }))
  .filter((p) => !skip.has(p.rel))
  .map((p) => ({ ...p, text: readFileSync(p.file, "utf8") }));
pages.push({ rel: "ROADMAP.md", file: join(repo, "ROADMAP.md"), text: readFileSync(join(repo, "ROADMAP.md"), "utf8"), root: true });

// Render all diagrams in one browser session.
const sources = pages.flatMap((p) => [...p.text.matchAll(MERMAID)].map((m) => m[2]));
const svgs = await renderMermaid(sources);
const used = new Set(sources.map(mermaidKey));
const pruned = pruneMermaid(used, process.env.BOXFORK_MERMAID_ASIDE);
let d = 0;
rmSync(diagramsOut, { recursive: true, force: true });
mkdirSync(diagramsOut, { recursive: true });
sources.forEach((s, i) => writeFileSync(join(diagramsOut, mermaidKey(s) + ".svg"), standalone(svgs[i])));

for (const page of pages) {
  const { rel } = page;
  let text = page.text;
  const m = text.match(/^# (.+)\n/m);
  const title = m ? m[1].trim() : rel;
  if (m) text = text.replace(m[0], "");
  text = text.replace(MERMAID, (all, indent, source, offset, whole) => {
    const svg = svgs[d++];
    const label = labelOf(whole, offset, source, title);
    const w = naturalWidth(svg);
    // A wide diagram keeps 70% of its size at least, and the reader scrolls it sideways.
    // A very wide diagram fits the column, so the reader sees all of it, and opens it at full size to read it.
    const big = w > 760 ? `<a class="bf-mermaid-full" href="/diagrams/${mermaidKey(source)}.svg">Open the diagram at full size</a>` : "";
    return `${indent}<figure class="bf-mermaid" style="--w:${w > 1600 ? 0 : w}px"><div class="bf-mermaid-scroll" role="img" aria-label="${escapeAttr(label)}" tabindex="0">${svg}</div>${big}</figure>`;
  });
  // Links: the roadmap is one level up from docs/.
  const linkBase = page.root ? "../" : "";
  text = text.replace(/\]\(([^)\s]+)\)/g, (all, t) => {
    if (page.root && !/^(https?:|mailto:|#)/.test(t)) {
      return "](" + (t.startsWith("docs/") ? rewrite(t.slice(5), "x.md") : rewrite(linkBase + t, "x.md")) + ")";
    }
    return "](" + rewrite(t, rel) + ")";
  });
  const editPath = page.root ? rel : "docs/" + rel;
  const fm = `---\ntitle: ${JSON.stringify(title)}\neditUrl: ${JSON.stringify(blob.replace("/blob/", "/edit/") + editPath)}\n---\n\n`;
  const dest = join(out, slugOf(rel) + ".md");
  mkdirSync(dirname(dest), { recursive: true });
  writeFileSync(dest, fm + text);
}
console.log(`sync-docs: ${pages.length} pages, ${sources.length} diagrams${pruned ? `, ${pruned} unused diagram file(s)` : ""}`);
if (!existsSync(join(out, "index.mdx"))) throw new Error("index.mdx is missing");

// The skill for agents has one source, skills/boxfork/SKILL.md. The site serves the same bytes at /skill.md.
const skill = join(repo, "skills", "boxfork", "SKILL.md");
if (!existsSync(skill)) throw new Error("skills/boxfork/SKILL.md is missing");
writeFileSync(resolve(here, "..", "public", "skill.md"), readFileSync(skill));
