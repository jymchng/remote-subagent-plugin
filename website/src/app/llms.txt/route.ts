import { SITE } from "@/lib/site";
import { installOne, installTwo, installUnattended, commands, limits } from "@/lib/site-data";

/**
 * An agent-readable summary of the site, served as plain text at /llms.txt so a coding
 * assistant can read the product without scraping HTML. Kept in step by hand with the page.
 */
function build(): string {
  const lines: string[] = [
    `# ${SITE.name} — ${SITE.fullName}`,
    "",
    `> ${SITE.description}`,
    "",
    "RSAP is a Claude Code plugin plus one static Go daemon per machine. Machines on the same mesh can",
    "start Claude Code sessions on each other and message any session with Claude Code's own SendMessage.",
    "It is not an orchestrator, a dashboard or an agent framework, and it does not change Claude Code settings.",
    "",
    `- Site: ${SITE.url}`,
    `- Source: ${SITE.repo}`,
    `- Version: ${SITE.version} (${SITE.license})`,
    "- Platform: Linux, amd64 and arm64. On macOS only the install and the daemon are tested; Windows is not supported.",
    "",
    "## Install",
    "",
    "First machine (asks for a name and an address):",
    "",
    "```bash",
    installOne,
    "```",
    "",
    "First machine, without questions:",
    "",
    "```bash",
    installUnattended,
    "```",
    "",
    "The installer prints the command for the next machine, with a one-time join token:",
    "",
    "```bash",
    installTwo,
    "```",
    "",
    "Ports: TCP 7777 for mesh links, 7778 to join. Pin a release with `--version vX.Y.Z`.",
    "",
    "## Commands",
    "",
    ...commands.map((c) => `- \`${c.command}\` — ${c.purpose}`),
    "",
    "## How it works",
    "",
    "A PreToolUse hook on `Agent|Task` answers the call itself and always denies it, so no local subagent",
    "runs; the reply goes in `permissionDecisionReason` and starts with `[DO NOT BE ALARMED]`. A SessionStart",
    "hook tells the model which machines and sessions exist. Messages travel",
    "UDS ⇄ mTLS (TCP) ⇄ UDS, ordered and at-least-once, surviving restarts on either side.",
    "",
    "## Limits and trust",
    "",
    ...limits.map((l) => `- **${l.title}.** ${l.body}`),
    "",
    `Usage reference (spawn options, nesting, SSH hosts, settings): ${SITE.repo}/blob/main/docs/USAGE.md`,
    `Full security model: ${SITE.repo}/blob/main/prds/22-security-model.md`,
    "",
  ];
  return lines.join("\n");
}

export function GET() {
  return new Response(build(), {
    headers: { "Content-Type": "text/plain; charset=utf-8" },
  });
}
