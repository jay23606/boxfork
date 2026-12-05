# The boxfork.dev site

This directory holds the website at [boxfork.dev](https://boxfork.dev).
The site uses [Astro Starlight](https://starlight.astro.build).

The pages of the documentation are not in this directory.
`scripts/sync-docs.mjs` copies them from [`../docs`](../docs) before each build.
Thus `docs/` stays the one source, and you must not edit the copies in `src/content/docs/`.
Only the home page, `src/content/docs/index.mdx`, is written here.

## Work on the site

```sh
npm install
npm run dev      # copies docs/ and starts a local server
npm run build    # copies docs/ and builds the site into dist/
```

## Deploy the site

The site is a Cloudflare Worker with static files only.
`cloudflare.config.ts` gives the name of the Worker and the domains `boxfork.dev` and `www.boxfork.dev`.
A maintainer with access to the Cloudflare account deploys it:

```sh
npm run deploy   # builds, then runs `cf deploy ./dist`
```

The video on the home page is `public/media/boxfork-how-it-works.mp4`.
