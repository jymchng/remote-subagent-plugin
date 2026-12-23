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
    purpose: "Every session in the mesh, with role, status, label and address. --tree puts each under the session that started it.",
  },
  {
    command: "rsap spawn local|remote <prompt>",
    purpose: "Start a session. Placement by --machine name or auto, plus --model and --name. --allow-spawn N lets it start sessions itself; --worktree main gives it a Git worktree of its own.",
  },
  {
    command: "rsap result <address> · rsap wait <address>...",
    purpose: "Read what a session on any machine answered last; wait until one or several are done.",
  },
  {
    command: "rsap fetch <address> · rsap cp <address>:<path> <local>",
    purpose: "With --repo a session gets a copy of your repository, uncommitted changes included. Fetch brings its work back as a branch; cp copies single files.",
  },
  {
    command: "rsap move <address> <machine>",
    purpose: "Move an idle session to another machine with its conversation, files and alias.",
  },
  {
    command: "rsap send <address> <text>",
    purpose: "Message a session by its uds: address or its @alias. --wait SECONDS prints its answer.",
  },
  {
    command: "rsap stop <address>",
    purpose: "Stop a session. A later message to it, or rsap resume, starts it again. --tree also stops every session below it.",
  },
  {
    command: "rsap resume <address> [message]",
    purpose: "Start a stopped session again, with an optional first message.",
  },
  {
    command: "rsap machines --detail · rsap tail [<address>]",
    purpose: "Each machine's RAM, disk, CPU and sessions; messages and spawns as they happen.",
  },
  {
    command: "rsap alias set|rm|ls · rsap spool ls|purge",
    purpose: "Rename a session across the mesh; see or drop messages queued for other machines.",
  },
  {
    command: "rsap msg <msg_id>",
    purpose: "What became of a message: queued, written, seen or dropped, and why.",
  },
  {
    command: "rsap ssh add <name> <user@host>",
    purpose: "Run sessions on a machine that has only sshd and Claude Code, with no install or join.",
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

/** Recordings of real terminals, made with tools/termrec.py; the data is in src/recordings/. */
export const recordings = [
  {
    id: "install",
    terminal: "studio",
    title: "A fifth machine joins over SSH",
    caption:
      "The README's command, on a machine that can reach the mesh only by SSH. Then its view of the mesh: one link of its own, to cloud, and a way to every other machine through it.",
  },
  {
    id: "spawn",
    terminal: "laptop · claude",
    title: "One prompt, three computers",
    caption:
      "Claude starts a RemoteClaudeSession on a cloud VM and on two Codespaces in one turn. Each reports its own kernel, CPU count and boot ID, and Claude puts them in one table.",
  },
  {
    id: "everyone",
    terminal: "laptop",
    title: "Eight machines, everyone hears everyone",
    caption:
      "A Claude session on each of eight machines writes to the other seven. A tick means that the message was found in the receiver's own transcript, from the right sender. They run on four computers, two on each.",
  },
  {
    id: "message",
    terminal: "laptop · claude",
    title: "Ask two sessions, get two answers",
    caption:
      "Claude writes to two running sessions with its own SendMessage and ends its turn. Their answers arrive as messages, and it reports both.",
  },
  {
    id: "move",
    terminal: "desk",
    title: "A session moves and remembers",
    caption:
      "A session on desk is given a code word, moved to cloud, and asked for it at its old name. It still knows the word, and uname now names the cloud VM's kernel.",
  },
] as const;

export const evidence = [
  {
    id: "01",
    src: "/evidences/01-alpha-one-line-install-creates-the-mesh.webp",
    title: "One command creates the mesh",
    caption:
      "The README's install on a fresh Codespace: rsap 2.2.0 downloaded and checksum-verified, the mesh created, the Claude Code plugin and the service installed, the daemon started, and the command for the next machine printed.",
    width: 1952,
    height: 999,
  },
  {
    id: "02",
    src: "/evidences/02-beta-joins-with-the-printed-command.webp",
    title: "The printed command joins it",
    caption:
      "On a second Codespace, the command alpha printed joins the mesh with its one-time token. The link to alpha is up as soon as the daemon starts.",
    width: 1598,
    height: 801,
  },
  {
    id: "03",
    src: "/evidences/03-alpha-starts-three-remote-sessions-on-beta.webp",
    title: "Three sessions, one prompt",
    caption:
      "Alpha's foreground session started three RemoteClaudeSession sessions on beta in one turn. Each replied with beta's hostname; each reply names the alias, id and uds: address.",
    width: 2078,
    height: 1424,
  },
  {
    id: "04",
    src: "/evidences/04-beta-starts-three-remote-sessions-on-alpha.webp",
    title: "The same, in reverse",
    caption:
      "Beta's foreground session started three sessions on alpha. The mesh has no client or server machine; every member can do this.",
    width: 2078,
    height: 1395,
  },
  {
    id: "05",
    src: "/evidences/05-alpha-claude-agents.webp",
    title: "Claude Code's own agent list, on alpha",
    caption:
      "claude agents on alpha shows the three [REMOTE] sessions that beta started there, each finished with alpha's hostname.",
    width: 2078,
    height: 687,
  },
  {
    id: "06",
    src: "/evidences/06-beta-claude-agents.webp",
    title: "And on beta",
    caption:
      "The three sessions alpha started on beta. Sessions run on the machine they were placed on, as ordinary background sessions.",
    width: 2078,
    height: 687,
  },
  {
    id: "07",
    src: "/evidences/07-rsap-ls-every-session-in-the-mesh.webp",
    title: "Every session, mesh-wide",
    caption:
      "rsap ls lists the sessions of both machines with the address to message each one.",
    width: 1560,
    height: 375,
  },
  {
    id: "08",
    src: "/evidences/08-sendmessage-round-trip-alpha-to-beta.webp",
    title: "A message round trip across machines",
    caption:
      "Alpha sends a session on beta a request with SendMessage; the session writes a file on beta and its replies arrive back in alpha's terminal.",
    width: 2078,
    height: 1368,
  },
  {
    id: "09",
    src: "/evidences/09-plain-remote-session-answers-a-message.webp",
    title: "Any started session answers messages",
    caption:
      "A session started with a plain task answers a later request. Before 2.3.0, Claude Code's auto-mode check could refuse such a reply; the run found it and the fix shows here.",
    width: 2078,
    height: 1395,
  },
  {
    id: "10",
    src: "/evidences/10-remote-session-builds-the-url-shortener.webp",
    title: "A real task on the other machine",
    caption:
      "A session on beta builds a FastAPI URL shortener with tests, and reports its result when alpha asks by message.",
    width: 2078,
    height: 1395,
  },
  {
    id: "11",
    src: "/evidences/11-beta-pytest-coverage-and-mesh.webp",
    title: "Checked where the work was done",
    caption:
      "On beta, the tester (not the model) runs pytest --cov on that code: 3 passed, 95% coverage. The mesh link is still up.",
    width: 1598,
    height: 546,
  },
];

export const limits = [
  {
    title: "Linux first",
    body: "amd64 and arm64. On macOS the install, the daemon and uninstall are tested in CI; sessions across machines are not. Windows is not supported.",
  },
  {
    title: "Every machine links to every other",
    body: "Fine for a handful of machines. With no direct link, messages, registry updates and spawn/stop calls travel through up to two other machines, and messages between hosts reached by SSH through up to three.",
  },
  {
    title: "Trust is flat by design",
    body: "Any machine in a mesh can make any other machine run claude with an arbitrary prompt in auto permission mode. That is remote code execution by design. Add only machines you trust equally.",
  },
  {
    title: "Some performance targets are missed",
    body: "On a 4-vCPU machine: about 10,000 messages/s across the mesh against a 100,000 target, 2.9% idle CPU with 10,000 sessions against 1%, and a 41 ms p99 between machines against 10 ms. Every message was delivered. Details in docs/PERFORMANCE.md.",
  },
  {
    title: "Shown on two machines, not on fifty",
    body: "The recorded runs used two hosts each, one of them with five daemons in all. Larger meshes (up to 25 daemons) were measured with the load test on one host, not with real Claude Code sessions.",
  },
  {
    title: "A burst arrives merged",
    body: "Claude Code drops cross-session messages sent faster than about one per second, so RSAP writes to a session at most every 1.2 seconds and merges what arrives in between into one message.",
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
    q: "How does Claude learn that a session is done?",
    a: "If the answer is not there when the spawn returns, it arrives later as a message from the session, once its first turn ends. --notify every sends one after every turn. rsap wait and rsap result, and the prompts /wait and /result in Claude, get answers on demand.",
  },
  {
    q: "Can a started session start others?",
    a: "Only if you allow it. --allow-spawn N on a spawn gives the new session that right for N levels. A tree goes at most 3 levels deep, with 16 sessions running and 64 over its life started by spawned sessions; the limits are settings. rsap stop --tree ends a whole tree.",
  },
  {
    q: "Does it work with other coding agents?",
    a: "Yes. A session can be one of Codex, fdx, onlybash or OpenCode instead of Claude Code, if that program is installed on the machine that runs it: ask Claude for a Codex session on box2, or run rsap spawn remote --machine box2 --with codex. It takes and sends messages like the others. The real programs were tested on one machine, with canned model answers.",
  },
  {
    q: "Do I have to install RSAP on every machine?",
    a: "No. A machine you reach by SSH needs only sshd, an account and a signed-in Claude Code: rsap ssh add registers it, and every machine of the mesh can then start sessions there. A machine that accepts no connections can join with --no-listen.",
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
