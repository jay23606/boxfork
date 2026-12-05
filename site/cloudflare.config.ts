import { defineConfig } from "cf/config";

// The boxfork.dev site: static files only, built by `npm run build` into dist/.
export default defineConfig({
  worker: {
    name: "boxfork-site",
    compatibilityDate: "2026-12-01",
    domains: ["boxfork.dev", "www.boxfork.dev"],
    assets: { htmlHandling: "auto-trailing-slash", notFoundHandling: "404-page" },
  },
});
