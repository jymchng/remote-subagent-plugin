import { SectionHeading } from "@/components/section-heading";
import { Reveal } from "@/components/reveal";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion";
import { GitBranch, RadioTower, ShieldCheck, Waypoints } from "lucide-react";

const design = [
  {
    icon: Waypoints,
    title: "Membership, not accounts",
    body: "A machine joins with a short-lived, single-use token signed by the mesh CA. Server certificates are issued under that CA, and every link is mutual TLS. There is no user directory or tenant model.",
  },
  {
    icon: RadioTower,
    title: "Gossip and failure detection",
    body: "Joiners learn only the seed, then machines gossip addresses until every machine links to every other. SWIM probes with indirect probes mark an unresponsive machine suspect, then dead, and learn when it comes back.",
  },
  {
    icon: GitBranch,
    title: "Relay when there is no direct link",
    body: "A message can cross a linked third machine, up to two hops for spawn/stop. Frames from a relayed machine are signed at the origin, so a relay cannot forge another machine's sessions.",
  },
  {
    icon: ShieldCheck,
    title: "Revocation that actually bites",
    body: "rsap mesh revoke writes a CA-signed list of names and certificate serials that gossips mesh-wide. Links to a revoked machine are closed and refused, and its old sessions show as orphaned.",
  },
];

const faq = [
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

export function Design() {
  return (
    <section id="design" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="Design notes"
          title="Small protocol, stated plainly."
          description="The interesting parts are the join, the link and the queue. Each one is documented in the repository's prds/ directory, including the parts that were not built."
        />

        <div className="mt-10 grid gap-4 sm:grid-cols-2">
          {design.map((item, index) => (
            <Reveal key={item.title} delay={index * 0.04}>
              <div className="flex h-full gap-4 rounded-xl border border-border bg-card/40 p-5">
                <span className="inline-flex size-9 shrink-0 items-center justify-center rounded-lg bg-secondary/70 text-brand ring-1 ring-border">
                  <item.icon className="size-4" aria-hidden="true" />
                </span>
                <div>
                  <h3 className="text-sm font-medium text-foreground">{item.title}</h3>
                  <p className="mt-1.5 text-[13px] leading-relaxed text-muted-foreground">
                    {item.body}
                  </p>
                </div>
              </div>
            </Reveal>
          ))}
        </div>

        <Reveal className="mt-14">
          <div className="grid gap-8 lg:grid-cols-[0.42fr_0.58fr] lg:gap-14">
            <div>
              <h3 className="text-xl font-semibold tracking-tight text-foreground">Questions</h3>
              <p className="mt-3 text-sm leading-relaxed text-muted-foreground">
                The answers here come from the code and the design records, not from a marketing
                page. Where something is untested, it says so.
              </p>
            </div>
            <Accordion multiple className="w-full">
              {faq.map((item, index) => (
                <AccordionItem
                  key={item.q}
                  value={index}
                  className="border-border px-0"
                >
                  <AccordionTrigger className="py-4 text-left text-[14.5px] font-medium text-foreground hover:no-underline">
                    {item.q}
                  </AccordionTrigger>
                  <AccordionContent className="pb-4 text-sm leading-relaxed text-muted-foreground">
                    {item.a}
                  </AccordionContent>
                </AccordionItem>
              ))}
            </Accordion>
          </div>
        </Reveal>
      </div>
    </section>
  );
}
