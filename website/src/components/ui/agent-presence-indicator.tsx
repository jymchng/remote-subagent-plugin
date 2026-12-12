"use client";

import * as React from "react";
import { cn } from "@/lib/utils";

export type AgentPresence = "ready" | "busy" | "paused" | "offline";

export interface AgentPresenceIndicatorProps {
  status: AgentPresence;
  className?: string;
}

const labels: Record<AgentPresence, string> = {
  ready: "Ready",
  busy: "Working",
  paused: "Paused",
  offline: "Offline",
};

/** CPNUI agent-presence-indicator: an accessible dot plus word for a session's state. */
export function AgentPresenceIndicator({ status, className }: AgentPresenceIndicatorProps) {
  return (
    <span
      role="status"
      className={cn("inline-flex items-center gap-1.5 text-xs text-muted-foreground", className)}
    >
      <i
        aria-hidden="true"
        className={cn(
          "size-1.5 rounded-full",
          status === "ready" && "bg-signal-up",
          status === "busy" && "animate-pulse bg-signal-warn motion-reduce:animate-none",
          status === "paused" && "bg-brand",
          status === "offline" && "bg-muted-foreground/60",
        )}
      />
      {labels[status]}
    </span>
  );
}
