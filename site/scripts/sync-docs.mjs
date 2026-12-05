// Copies the pages of ../docs into src/content/docs, so that docs/ stays the one source.
// It takes the title from the first "# " line and changes relative links into site or GitHub links.
import { readFileSync, writeFileSync, mkdirSync, readdirSync, statSync, rmSync, existsSync } from "node:fs";
import { join, dirname, relative, posix, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const repo = resolve(here, "..", "..");
const src = join(repo, "docs");
const out = resolve(here, "..", "src", "content", "docs");
const blob = "https://github.com/mvplab-ai/boxfork/blob/main/";
const skip = new Set(["README.md"]);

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
  return blob + abs + (hash ? "#" + hash : "");
}

for (const entry of readdirSync(out)) {
  if (entry !== "index.mdx") rmSync(join(out, entry), { recursive: true, force: true });
}

let n = 0;
for (const file of walk(src)) {
  const rel = relative(src, file).split("\\").join("/");
  if (skip.has(rel)) continue;
  let text = readFileSync(file, "utf8");
  const m = text.match(/^# (.+)\n/m);
  const title = m ? m[1].trim() : rel;
  if (m) text = text.replace(m[0], "");
  text = text.replace(/\]\(([^)\s]+)\)/g, (all, t) => "](" + rewrite(t, rel) + ")");
  const fm = `---\ntitle: ${JSON.stringify(title)}\neditUrl: ${JSON.stringify(blob.replace("/blob/", "/edit/") + "docs/" + rel)}\n---\n\n`;
  const dest = join(out, slugOf(rel) + ".md");
  mkdirSync(dirname(dest), { recursive: true });
  writeFileSync(dest, fm + text);
  n++;
}
console.log(`sync-docs: ${n} pages from docs/`);
if (!existsSync(join(out, "index.mdx"))) throw new Error("index.mdx is missing");
