"use client";

import * as React from "react";
import Image from "next/image";
import { ArrowRight, Terminal, Waypoints, ShieldCheck } from "lucide-react";
import { Badge } from "@/components/ui/badge";
import { CommandLine } from "@/components/command-line";
import { MeshDiagram } from "@/components/mesh-diagram";
import { installOne } from "@/lib/site-data";
import { SITE } from "@/lib/site";

const stats = [
  { value: "1", label: "static Go binary per machine" },
  { value: "0", label: "Python or runtime to install" },
  { value: "2", label: "TCP ports to open" },
  { value: "4", label: "targets in every signed release" },
];

export function Hero() {
  return (
    <section id="top" className="relative overflow-hidden border-b border-border">
      <div aria-hidden="true" className="pointer-events-none absolute inset-0 -z-10">
        <div className="grid-lines absolute inset-0 opacity-[0.28]" />
        <div className="glow-brand absolute inset-x-0 top-0 h-[520px]" />
        <div className="absolute inset-x-0 bottom-0 h-40 bg-gradient-to-t from-background to-transparent" />
      </div>

      <div className="mx-auto grid min-w-0 max-w-6xl grid-cols-1 items-center gap-12 px-5 pt-16 pb-20 lg:grid-cols-[1.05fr_1fr] lg:pt-24 lg:pb-24">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <Badge
              variant="outline"
              className="gap-1.5 rounded-full border-border bg-secondary/40 px-2.5 py-1 font-mono text-[11px] font-normal text-muted-foreground"
            >
              <span aria-hidden="true" className="size-1.5 rounded-full bg-signal-up" />
              Claude Code plugin
            </Badge>
            <Badge
              variant="outline"
              className="rounded-full border-border bg-secondary/40 px-2.5 py-1 font-mono text-[11px] font-normal text-muted-foreground"
            >
              v{SITE.version}
            </Badge>
            <Badge
              variant="outline"
              className="rounded-full border-border bg-secondary/40 px-2.5 py-1 font-mono text-[11px] font-normal text-muted-foreground"
            >
              Linux · amd64 / arm64
            </Badge>
          </div>

          <h1 className="mt-6 text-4xl font-semibold leading-[1.05] tracking-[-0.035em] text-balance text-foreground sm:text-5xl lg:text-[3.4rem]">
            Claude Code sessions on{" "}
            <span className="text-brand">every machine</span> you own.
          </h1>
          <p className="mt-5 max-w-xl text-[16px] leading-relaxed text-pretty text-muted-foreground">
            Machines running Claude Code form a mesh. From any session, start a{" "}
            <code className="rounded bg-secondary/70 px-1.5 py-0.5 font-mono text-[13px] text-foreground/90">
              RemoteClaudeSession
            </code>{" "}
            on another machine, then message either side with Claude Code&rsquo;s own{" "}
            <code className="rounded bg-secondary/70 px-1.5 py-0.5 font-mono text-[13px] text-foreground/90">
              SendMessage
            </code>
            . No orchestrator, no dashboard, no agent framework.
          </p>

          <div className="mt-8 w-full min-w-0 max-w-xl">
            <div className="mb-2 flex items-center gap-2 font-mono text-[11px] tracking-[0.06em] text-muted-foreground uppercase">
              <Terminal className="size-3.5 text-brand" aria-hidden="true" />
              first machine
            </div>
            <CommandLine code={installOne} label="Install RSAP on the first machine" />
            <p className="mt-2.5 text-xs text-muted-foreground">
              The installer prints the exact command for the next machine, with a one-time join
              token.
            </p>
          </div>

          <div className="mt-8 flex flex-wrap items-center gap-3">
            <a
              href="#install"
              className="inline-flex h-10 items-center gap-2 rounded-md bg-primary px-4 text-sm font-medium text-primary-foreground transition-colors duration-200 hover:bg-primary/85 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
            >
              Set up a mesh
              <ArrowRight className="size-4" aria-hidden="true" />
            </a>
            <a
              href="#recordings"
              className="inline-flex h-10 items-center gap-2 rounded-md border border-border bg-secondary/40 px-4 text-sm font-medium text-foreground transition-colors duration-200 hover:bg-secondary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            >
              See the recorded run
            </a>
          </div>

          <dl className="mt-12 grid grid-cols-2 gap-x-6 gap-y-6 border-t border-border pt-7 sm:grid-cols-4">
            {stats.map((stat) => (
              <div key={stat.label}>
                <dt className="sr-only">{stat.label}</dt>
                <dd className="font-mono text-2xl font-medium tracking-tight text-foreground">
                  {stat.value}
                </dd>
                <dd className="mt-1.5 text-xs leading-snug text-muted-foreground">{stat.label}</dd>
              </div>
            ))}
          </dl>
        </div>

        <div className="relative min-w-0">
          <div className="mb-4 flex items-center justify-between gap-3">
            <span className="inline-flex items-center gap-2 font-mono text-[11px] tracking-[0.06em] text-muted-foreground uppercase">
              <Waypoints className="size-3.5 text-brand" aria-hidden="true" />
              the mesh
            </span>
            <span className="inline-flex items-center gap-1.5 font-mono text-[11px] text-muted-foreground">
              <ShieldCheck className="size-3.5 text-signal-up" aria-hidden="true" />
              mTLS, one link per pair
            </span>
          </div>
          <MeshDiagram />
          <div className="mt-4 flex items-center gap-3 rounded-xl border border-border bg-card/50 p-3">
            <Image
              src="/brand/rsap-logo.webp"
              alt=""
              width={48}
              height={48}
              className="size-11 shrink-0 object-contain"
            />
            <p className="text-xs leading-relaxed text-muted-foreground">
              One daemon per machine keeps a silent socket for every session it can reach. A reply
              names an address; <span className="font-mono text-foreground/80">SendMessage</span>{" "}
              does the rest. Start with the{" "}
              <a
                href="#install"
                className="underline decoration-border underline-offset-4 transition-colors hover:text-foreground focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
              >
                install steps
              </a>{" "}
              or the{" "}
              <a
                href="#questions"
                className="underline decoration-border underline-offset-4 transition-colors hover:text-foreground focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
              >
                questions
              </a>
              .
            </p>
          </div>
        </div>
      </div>
    </section>
  );
}

export { Hero as default };
