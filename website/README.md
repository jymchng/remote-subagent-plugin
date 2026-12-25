# RSAP website

The marketing and documentation site for RSAP, built with Next.js (App Router), Tailwind CSS
v4 and shadcn/ui components. Two components come from the CPNUI registry through its MCP server
(`@cpnui`): `navigation-header` and `copy-button`, themed to the site's tokens.

Live at <https://rsap.cc-plugins.uvwx.ai>, deployed by Netlify from `main`.

## Run

```bash
cd website
npm install
npm run dev        # http://localhost:3000
npm run build      # production build (also type-checks)
npm run lint
```

## Layout

| path | what |
|---|---|
| `src/app/page.tsx` | the one page; sections are composed here, and its `metadata` sets the canonical URL |
| `src/components/sections/` | hero (a recording), recordings, how it works, install, commands, evidence, limits, design (with the FAQ), keep reading, final CTA |
| `src/components/ui/` | shadcn/ui primitives plus the CPNUI components |
| `src/components/blocks/navigation-header.tsx` | the CPNUI navigation header, themed |
| `src/lib/site.ts` | the site URL, name and description — the only place that names the domain |
| `src/lib/site-data.ts` | copy that has to match the repository (commands, limits, evidence, FAQ) |
| `public/install.sh` | the installer users pipe to `sh`; `npm run dev` and `npm run build` copy it from `scripts/install.sh`, and Git ignores it |
| `public/evidences/` | the README's screenshots, re-encoded as WebP |
| `public/brand/` | logo, favicon sizes and the 180 px Apple touch icon |

The content is a summary of `README.md`, `REQUIREMENTS.md` (private) and `prds/`; when one of those
changes a fact the site states (a port, a command, a limit, a version), update `site-data.ts`
or the matching section too.

## SEO

The page is fully prerendered, so every tag below is in the initial HTML.

| what | where |
|---|---|
| canonical URL, Open Graph and Twitter metadata | `src/lib/site.ts`, `src/app/layout.tsx`, `src/app/page.tsx` |
| social card (1200×630, generated at build time) | `src/app/opengraph-image.tsx`, fonts in `src/app/og-assets/fonts/` |
| structured data: `SoftwareApplication`, `WebSite`, `FAQPage` | `src/components/structured-data.tsx` |
| `robots.txt` and `sitemap.xml` | `src/app/robots.ts`, `src/app/sitemap.ts` |
| web manifest and icons | `src/app/manifest.ts`, `src/app/favicon.ico`, `public/brand/` |
| a plain-text summary for coding agents | `src/app/llms.txt/route.ts` |

The FAQ markup is generated from the same `faq` array the accordion renders, so a question
cannot be in the structured data without also being visible on the page.

## Deploy

Netlify builds this directory with `@netlify/plugin-nextjs` (settings in `netlify.toml` at the
repository root) on every push to `main`. The canonical host is
`https://rsap.cc-plugins.uvwx.ai`; if the site moves, change `SITE.url` in `src/lib/site.ts` and
the `Link` header in `netlify.toml`.
