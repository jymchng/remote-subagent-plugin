/**
 * Facts about the site itself. Everything that names the site (canonical URLs, the
 * sitemap, robots.txt, structured data) reads from here, so there is one place to change
 * when the site moves to its own domain.
 */
export const SITE = {
  url: "https://rsap.cc-plugins.uvwx.ai",
  name: "RSAP",
  /** The product name spelled out, used where a sentence needs it. */
  fullName: "Remote Subagent Proxy for Claude Code",
  tagline: "Claude Code sessions on every machine you own.",
  description:
    "Claude Code sessions on any machine: spawn a RemoteClaudeSession, message it, and get replies. One static Go binary per machine.",
  /** Kept under ~120 characters; social previews truncate around 125. */
  ogDescription:
    "Spawn Claude Code sessions on any machine of a mesh and message any of them. One static Go binary.",
  /** The action the social card and the page both push toward. */
  cta: "Set up a mesh",
  repo: "https://github.com/jymchng/remote-subagent-plugin",
  author: { name: "jymchng", url: "https://github.com/jymchng" },
  license: "MIT",
  version: "2.14.0",
  locale: "en",
} as const;

export function absoluteUrl(path = "/"): string {
  return new URL(path, SITE.url).toString();
}
