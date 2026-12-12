"use client";

import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { SectionHeading } from "@/components/section-heading";
import { Reveal } from "@/components/reveal";
import { Badge } from "@/components/ui/badge";
import { ArrowRight, Cable, MessageSquare, ShieldAlert, TerminalSquare } from "lucide-react";

const tabs = [
  {
    value: "spawn",
    label: "Spawn",
    icon: TerminalSquare,
    heading: "One tool call, served by a hook",
    body: "Claude Code sees an Agent call with subagent_type RemoteClaudeSession. A PreToolUse hook answers it and always denies it, so no local subagent starts. The reply, carried in the hook's denial, names the machine, alias, id, model and the address to message.",
    code: [
      "$ claude   # in any session of the mesh",
      "> Start a RemoteClaudeSession on box2 that builds the URL shortener.",
      "",
      "Started [REMOTE] shortener on machine box2.",
      "  alias:   shortener",
      "  id:      box2/6a6dc353",
      "  model:   claude-opus-5-5",
      "  address: uds:~/.rsap/peers/box2-6a6dc353.sock",
    ].join("\n"),
  },
  {
    value: "message",
    label: "Message",
    icon: MessageSquare,
    heading: "SendMessage, both ways",
    body: "The model sends with Claude Code's own SendMessage to the uds: address. RSAP rewrites the from field to a socket on the receiver's machine, so the other Claude can reply to it directly. No Claude Code setting is changed.",
    code: [
      "SendMessage(",
      '  to="uds:~/.rsap/peers/box2-6a6dc353.sock",',
      '  message="Build it with tests and tell me when it starts."',
      ")",
      "",
      "→ ordered delivery over the mesh",
      "← the session replies to uds:~/.rsap/peers/box1-1e992553.sock",
    ].join("\n"),
  },
  {
    value: "deliver",
    label: "Deliver",
    icon: Cable,
    heading: "Ordered, durable, at least once",
    body: "A send goes to a socket the local daemon keeps for the session, over the mesh to the machine that owns it, and into that session's own messaging socket. A durable queue survives restarts on either side, and the receiver deduplicates.",
    code: [
      "claude ─hook─▶ rsap daemon",
      "            ══ mTLS, one link per machine pair ══",
      "            rsap daemon ─▶ claude --bg",
      "",
      "uds:…/peers/box2-6a6dc353.sock",
      "  → queued at origin until acknowledged",
      "  → relay via a third machine when no direct link",
    ].join("\n"),
  },
];

export function HowItWorks() {
  return (
    <section id="how-it-works" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="How it works"
          title="The tool call is real to Claude Code. The subagent runs elsewhere."
          description="RSAP is a proxy in front of Claude Code's Agent and SendMessage tools. Every machine runs the same binary; nobody is the server."
        />

        <Reveal className="mt-10">
          <Tabs defaultValue="spawn" className="gap-0">
            <TabsList
              variant="line"
              className="h-auto w-full justify-start gap-1 overflow-x-auto border-b border-border pb-0 sm:gap-2"
            >
              {tabs.map((tab) => (
                <TabsTrigger
                  key={tab.value}
                  value={tab.value}
                  className="h-10 shrink-0 gap-2 rounded-none px-3 pb-3 text-sm data-active:text-foreground sm:px-4"
                >
                  <tab.icon className="size-4" aria-hidden="true" />
                  {tab.label}
                </TabsTrigger>
              ))}
            </TabsList>

            {tabs.map((tab) => (
              <TabsContent key={tab.value} value={tab.value} className="pt-8">
                <div className="grid gap-8 lg:grid-cols-[0.9fr_1.1fr] lg:gap-12">
                  <div>
                    <h3 className="text-lg font-semibold tracking-tight text-foreground">
                      {tab.heading}
                    </h3>
                    <p className="mt-3 text-[15px] leading-relaxed text-muted-foreground">
                      {tab.body}
                    </p>
                    <div className="mt-6 flex flex-wrap gap-2">
                      <Badge
                        variant="outline"
                        className="rounded-full border-border bg-secondary/40 font-mono text-[11px] font-normal text-muted-foreground"
                      >
                        ordered
                      </Badge>
                      <Badge
                        variant="outline"
                        className="rounded-full border-border bg-secondary/40 font-mono text-[11px] font-normal text-muted-foreground"
                      >
                        at-least-once
                      </Badge>
                      <Badge
                        variant="outline"
                        className="rounded-full border-border bg-secondary/40 font-mono text-[11px] font-normal text-muted-foreground"
                      >
                        mTLS
                      </Badge>
                      <Badge
                        variant="outline"
                        className="rounded-full border-border bg-secondary/40 font-mono text-[11px] font-normal text-muted-foreground"
                      >
                        relay ≤ 2 hops
                      </Badge>
                    </div>
                  </div>

                  <div className="overflow-hidden rounded-xl border border-border bg-[#070a0e]">
                    <div className="flex items-center gap-2 border-b border-border px-4 py-2.5">
                      <span aria-hidden="true" className="size-2 rounded-full bg-[#f26a15]/70" />
                      <span aria-hidden="true" className="size-2 rounded-full bg-border" />
                      <span aria-hidden="true" className="size-2 rounded-full bg-border" />
                      <span className="ml-2 font-mono text-[11px] text-muted-foreground">
                        {tab.value === "deliver" ? "topology" : "claude code"}
                      </span>
                    </div>
                    <pre className="max-h-[340px] overflow-auto p-4 font-mono text-[12px] leading-6 whitespace-pre-wrap break-words text-foreground/85">
                      <code>{tab.code}</code>
                    </pre>
                  </div>
                </div>
              </TabsContent>
            ))}
          </Tabs>
        </Reveal>

        <Reveal className="mt-14">
          <div className="grid gap-4 sm:grid-cols-[auto_1fr] sm:items-start sm:gap-5 rounded-xl border border-border bg-card/50 p-5 sm:p-6">
            <span className="grid size-10 shrink-0 place-items-center rounded-lg bg-brand/10 text-brand ring-1 ring-brand/25">
              <ShieldAlert className="size-5" aria-hidden="true" />
            </span>
            <div>
              <h3 className="flex flex-wrap items-center gap-2 text-sm font-medium text-foreground">
                Why the tool result looks like an error
                <code className="rounded bg-secondary/80 px-1.5 py-0.5 font-mono text-[11px] font-normal text-brand">
                  [DO NOT BE ALARMED]
                </code>
              </h3>
              <p className="mt-2 max-w-3xl text-sm leading-relaxed text-muted-foreground">
                A hook can only return text by blocking the call, so Claude Code renders the
                reply as a failed Agent call. It is not a failure: the text starts with{" "}
                <span className="font-mono text-foreground/85">[DO NOT BE ALARMED]</span> and
                everything below it is the real result. The call still appears as{" "}
                <span className="font-mono text-foreground/85">RemoteClaudeSession(…)</span>{" "}
                because Claude Code labels an Agent call by its subagent_type.
              </p>
              <a
                href="#evidence"
                className="mt-4 inline-flex items-center gap-1.5 text-sm font-medium text-brand transition-colors hover:text-brand/80 focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
              >
                See it in a recorded run
                <ArrowRight className="size-4" aria-hidden="true" />
              </a>
            </div>
          </div>
        </Reveal>
      </div>
    </section>
  );
}
