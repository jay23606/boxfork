# The boxfork.dev site

This directory holds the website at [boxfork.dev](https://boxfork.dev).
The site uses [Astro Starlight](https://starlight.astro.build).

## Where the pages come from

Most pages of the site are not in this directory.
`scripts/sync-docs.mjs` copies them from [`../docs`](../docs) and [`../ROADMAP.md`](../ROADMAP.md) before each build.
Thus `docs/` stays the one source for the reference and the internals.
The script also copies [`../skills/boxfork/SKILL.md`](../skills/boxfork/SKILL.md) to `public/skill.md`, so the site serves the skill for agents at `/skill.md` from one source.
Do not edit the copies in `src/content/docs/`.

These pages are written for the site only. They give a simple path for a new reader:

| Directory | Content |
|---|---|
| `src/content/docs/index.mdx` | The home page |
| `src/content/docs/start/` | The quickstart, and how boxfork works |
| `src/content/docs/concepts/` | One short page for each idea: sandbox, snapshot and fork, reset, pool, suspend, volumes, GPUs, clusters |
| `src/content/docs/use/` | Use with any LLM, and reinforcement learning |
| `src/content/docs/deploy/` | How to select a setup |

They follow the writing rules of [docs/STYLE.md](../docs/STYLE.md).
Each number on these pages must come from `docs/`, the README or the roadmap.
Mark each item that is not built as planned.
If you add a directory of site pages, add it to `KEEP` in `scripts/sync-docs.mjs` and to `.gitignore`.

## Diagrams

The pages in `docs/` use Mermaid diagrams.
`scripts/sync-docs.mjs` changes each diagram into an SVG figure at build time, so the site sends no script for them.

- `scripts/mermaid.mjs` renders the diagrams with Chromium through Playwright.
  It uses `BOXFORK_CHROME`, or Google Chrome, or the browser of Playwright.
- Each SVG is kept in `src/mermaid/`, with a name from the hash of its source.
  A build renders only a diagram that changed, so a build with no changed diagram needs no browser.
  Commit the new files in `src/mermaid/` with the change to `docs/`.
- The SVGs use the colours of the site through CSS variables, so they work in the light and the dark theme.
- With `BOXFORK_MERMAID_ASIDE=<directory>`, the sync moves the SVG files that no page uses to that directory.

The animated diagrams are Astro components in `src/components/`.
Each one has its complete picture as its plain style, and shows it when the reader asks for reduced motion.

## Work on the site

```sh
npm install
npm run dev      # copies docs/ and starts a local server
npm run build    # copies docs/, builds the site into dist/, and checks it
```

After the build, `scripts/check-dist.mjs` checks `dist/`. The build fails on one of these problems:

- a link on the site to a page, a file or an anchor that does not exist
- a Mermaid diagram that shows as code

If the check reports a broken link to `/_astro/ec.*.css` after a change to the settings of the code blocks, the cache of Astro is old.
Move `node_modules/.astro` away and build again.

## Deploy the site

The site is a Cloudflare Worker with static files only.
`cloudflare.config.ts` gives the name of the Worker and the domains `boxfork.dev` and `www.boxfork.dev`.
A maintainer with access to the Cloudflare account deploys it:

```sh
npm run deploy   # builds, then runs `cf deploy ./dist`
```

The films are in `public/media/`: `boxfork-how-it-works.mp4` on the home page, and `boxfork-clusters.mp4` on the page about clusters.
Each film has a poster image, and the pages load a film only when the reader starts it.
