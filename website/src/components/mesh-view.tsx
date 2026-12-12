"use client";

import * as React from "react";
import { AgentPresenceIndicator, type AgentPresence } from "@/components/ui/agent-presence-indicator";
import { Badge } from "@/components/ui/badge";

type Session = {
  id: string;
  alias: string;
  role: "fg" | "bg";
  label: "LOCAL" | "REMOTE" | null;
  status: AgentPresence;
  machine: "alpha" | "beta";
};

const sessions: Session[] = [
  { id: "alpha/1e992553", alias: "alpha-proj-1e99", role: "fg", label: null, status: "busy", machine: "alpha" },
  { id: "alpha/223d5f45", alias: "shortener", role: "bg", label: "REMOTE", status: "ready", machine: "beta" },
  { id: "alpha/c5f31090", alias: "docs-pass", role: "bg", label: "LOCAL", status: "ready", machine: "alpha" },
  { id: "beta/039ece24", alias: "tests", role: "bg", label: "REMOTE", status: "paused", machine: "beta" },
];

const machines = [
  { name: "alpha", link: "up", queued: 0, self: true },
  { name: "beta", link: "up", queued: 0, self: false },
];

function address(session: Session) {
  return `uds:~/.rsap/peers/${session.machine}-${session.id.split("/")[1]}.sock`;
}

/**
 * A snapshot of what `rsap mesh ls` and `rsap ls` print, drawn with the site's own
 * components. Not live data: it is there to show the shape of the output.
 */
export function MeshView() {
  return (
    <div className="overflow-hidden rounded-xl border border-border bg-card/40">
      <div className="flex items-center justify-between gap-3 border-b border-border px-4 py-2.5">
        <span className="font-mono text-[11px] text-muted-foreground">
          <span className="text-brand">$</span> rsap mesh ls
        </span>
        <span className="font-mono text-[11px] text-muted-foreground">2 machines</span>
      </div>
      <ul className="divide-y divide-border">
        {machines.map((machine) => (
          <li key={machine.name} className="flex items-center justify-between gap-4 px-4 py-2.5">
            <span className="flex items-center gap-2 font-mono text-xs text-foreground">
              {machine.name}
              {machine.self ? (
                <span className="font-mono text-[10px] text-muted-foreground">self</span>
              ) : null}
            </span>
            <span className="flex items-center gap-4 font-mono text-[11px] text-muted-foreground">
              <span className="inline-flex items-center gap-1.5 text-signal-up">
                <span aria-hidden="true" className="size-1.5 rounded-full bg-signal-up" />
                {machine.link}
              </span>
              <span>{machine.queued} queued</span>
            </span>
          </li>
        ))}
      </ul>

      <div className="flex items-center justify-between gap-3 border-y border-border px-4 py-2.5">
        <span className="font-mono text-[11px] text-muted-foreground">
          <span className="text-brand">$</span> rsap ls
        </span>
        <span className="font-mono text-[11px] text-muted-foreground">4 sessions</span>
      </div>
      <ul className="divide-y divide-border">
        {sessions.map((session) => (
          <li key={session.id} className="px-4 py-3">
            <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1.5">
              <span className="flex min-w-0 items-center gap-2">
                <span className="truncate font-mono text-xs text-foreground">{session.alias}</span>
                {session.label ? (
                  <Badge
                    variant="outline"
                    className="rounded-sm border-border bg-secondary/40 px-1.5 py-0 font-mono text-[10px] font-normal text-muted-foreground"
                  >
                    {session.label}
                  </Badge>
                ) : null}
              </span>
              <AgentPresenceIndicator status={session.status} />
            </div>
            <p className="mt-1.5 truncate font-mono text-[11px] text-muted-foreground">
              {address(session)}
            </p>
          </li>
        ))}
      </ul>
      <p className="border-t border-border px-4 py-2.5 text-[11px] text-muted-foreground">
        Sample output. Addresses are the run&rsquo;s shape, not a live mesh.
      </p>
    </div>
  );
}
