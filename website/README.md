# RSAP website

The marketing and documentation site for RSAP, built with Next.js (App Router), Tailwind CSS
v4 and shadcn/ui components. Two components come from the CPNUI registry through its MCP server
(`@cpnui`): `navigation-header` and `copy-button`; `agent-presence-indicator` is a small CPNUI
component carried in the same style. All are themed to the site's tokens.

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
| `src/app/page.tsx` | the one page; sections are composed here |
| `src/components/sections/` | hero, how it works, commands, evidence, install, design, limits, final CTA |
| `src/components/ui/` | shadcn/ui primitives plus the CPNUI components |
| `src/components/blocks/navigation-header.tsx` | the CPNUI navigation header, themed |
| `src/lib/site-data.ts` | copy that has to match the repository (commands, limits, evidence) |
| `public/evidences/` | the README's screenshots, re-encoded as WebP |
| `public/brand/rsap-logo.webp` | the README logo, trimmed and downscaled |

The content is a summary of `README.md`, `REQUIREMENTS.md` and `prds/`; when one of those
changes a fact the site states (a port, a command, a limit, a version), update `site-data.ts`
or the matching section too.

## Deploy

`netlify.toml` at the repository root builds `website/` with `@netlify/plugin-nextjs`.
The page is fully prerendered, so any host that can run Next.js will serve it.
