import { SITE } from "@/lib/site";

export const REPO = SITE.repo;

export const installOne = `curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/install.sh \\
  | bash -s -- --yes --name box1 --host <ADDRESS-OTHERS-USE-TO-REACH-THIS-MACHINE>`;

export const installTwo = `curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/install.sh \\
  | bash -s -- --yes --name box2 --token <TOKEN>`;

export const commands = [
  {
    command: "rsap mesh ls",
    purpose: "Every machine in the mesh, its link state and queue depth.",
  },
  {
    command: "rsap ls",
    purpose: "Every session in the mesh, with role, status, label and address.",
  },
  {
    command: "rsap spawn local|remote <prompt>",
    purpose: "Start a session. Placement by --machine name or auto, plus --model and --name.",
  },
  {
    command: "rsap send <address> <text>",
    purpose: "Message a session by its uds: address or its @alias.",
  },
  {
    command: "rsap stop <address>",
    purpose: "Stop a session; its address stops accepting messages.",
  },
  {
    command: "rsap status · rsap doctor",
    purpose: "Daemon health and self-checks. doctor --wire checks the messaging path.",
  },
  {
    command: "rsap upgrade",
    purpose: "Update to the latest signed release; the daemon restarts.",
  },
  {
    command: "rsap uninstall",
    purpose: "Remove binary, service and plugin. --purge also deletes the mesh identity.",
  },
];

export const evidence = [
  {
    id: "01",
    src: "/evidences/01-alpha-spawns-three-remote-sessions-on-beta.webp",
    title: "Three sessions, one prompt",
    caption:
      "Alpha's foreground session started three RemoteClaudeSession tools on beta in one turn. Each reply names the machine, alias, id and uds: address.",
    width: 1938,
    height: 1764,
  },
  {
    id: "02",
    src: "/evidences/02-beta-spawns-three-remote-sessions-on-alpha.webp",
    title: "The same, in reverse",
    caption:
      "Beta's foreground session started three sessions on alpha. The mesh does not have a client or a server machine; every member can do this.",
    width: 1938,
    height: 1878,
  },
  {
    id: "03",
    src: "/evidences/03-alpha-claude-agents-and-rsap-ls.webp",
    title: "Agents hub and mesh-wide list",
    caption:
      "claude agents on alpha lists local background sessions; rsap ls lists every session on both machines with the address to message.",
    width: 1673,
    height: 801,
  },
  {
    id: "04",
    src: "/evidences/04-beta-claude-agents-and-rsap-ls.webp",
    title: "Seen from beta",
    caption:
      "The same two commands on beta. Sessions are owned by the machine they run on and are visible from anywhere in the mesh.",
    width: 1673,
    height: 830,
  },
  {
    id: "05",
    src: "/evidences/05-mesh-and-remote-file.webp",
    title: "Mesh state and a remote write",
    caption:
      "rsap mesh ls on both machines, then a file written on beta by a session that alpha started. The work happened where the session lived.",
    width: 1686,
    height: 630,
  },
];

export const limits = [
  {
    title: "Linux only",
    body: "amd64 and arm64. macOS and Windows are untested, and no claim is made for them.",
  },
  {
    title: "Every machine links to every other",
    body: "Fine for a handful of machines. With no direct link, messages, registry updates and spawn/stop calls can travel through up to two other machines.",
  },
  {
    title: "Trust is flat by design",
    body: "Any machine in a mesh can make any other machine run claude with an arbitrary prompt in auto permission mode. That is remote code execution by design. Add only machines you trust equally.",
  },
  {
    title: "Some performance targets were missed",
    body: "On a shared, heavily loaded host: spool appends 3.2 to 4.6k/s against a 10k/s target, control-message p99 about 100 ms against 20 ms, link throughput 82k frames/s against 200k/s. Not re-measured on a quiet host.",
  },
  {
    title: "Messaging between sessions is tested but not recorded",
    body: "SendMessage in both directions, replies across the mesh and a remote session writing a file were exercised in the two-Codespace run and read from terminal captures. Only spawning, session lists and mesh state were saved as screenshots.",
  },
  {
    title: "Pace your sends",
    body: "Claude Code drops cross-session messages sent faster than about one per second, so a sender has to space them out.",
  },
  {
    title: "No independent security review yet",
    body: "The trust model and the PKI are documented, but nobody outside the project has audited them.",
  },
];

/** The questions the page answers. Kept here so the FAQ markup and the visible accordion cannot drift. */
export const faq = [
  {
    q: "Do I need to change any Claude Code setting?",
    a: "No. RSAP uses the sockets Claude Code already opens for cross-session messages (messagingSocketPath, or $CLAUDE_CODE_MESSAGING_SOCKET in the session's tools) and rewrites the from field so a reply reaches a socket on the receiver's machine. No crossSessionInbound setting is needed.",
  },
  {
    q: "Why does Claude see an Agent call at all?",
    a: "A hook cannot rename a tool or add a new one. Claude Code labels an Agent call by its subagent_type, so the call is made with subagent_type RemoteClaudeSession (or LocalClaudeSession) and a PreToolUse hook answers it. Claude Code cannot render a hook's updatedInput, so the honest way to answer is to deny the call with the reply as the reason.",
  },
  {
    q: "Where do the sessions run?",
    a: "On the machine that owns them, as claude --bg sessions in auto permission mode, named with a [REMOTE] or [LOCAL] prefix and visible in that machine's claude agents. A running background session cannot take a resumed message directly, so RSAP stops it, waits for the pid to exit, and resumes the same session with the new message.",
  },
  {
    q: "Does it survive a restart?",
    a: "The queue is durable on both sides and the receiver deduplicates. Delivery is ordered and at-least-once; a message acknowledged at the origin is not lost when the daemon restarts. Registry state is persisted to ~/.rsap/registry.db.",
  },
  {
    q: "What happens when a machine leaves?",
    a: "rsap down announces the leave. Other machines show it as left and keep its sessions as unreachable rather than guessing they are gone. When it returns, gossip brings it back to up and its sessions become reachable again.",
  },
  {
    q: "How is a machine's name chosen?",
    a: "RSAP_MACHINE if set, otherwise the name in the mesh identity, otherwise the hostname. Aliases for sessions are unique across the mesh: a spawn reserves the alias with a majority of live members and is refused with alias_taken on a majority refusal.",
  },
];
