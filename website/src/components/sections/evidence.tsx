"use client";

import * as React from "react";
import Image from "next/image";
import { Expand, X } from "lucide-react";
import { SectionHeading } from "@/components/section-heading";
import { Reveal } from "@/components/reveal";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogTitle,
  DialogTrigger,
} from "@/components/ui/dialog";
import { evidence } from "@/lib/site-data";

export function Evidence() {
  return (
    <section id="evidence" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="Evidence"
          title="A run on two machines, with the terminal captures kept."
          description="Two separate hosts, linked through tunnels, Claude Code 2.1.339. Each machine's foreground session started three sessions on the other. These images are the saved terminals from that run; click one to read it at full size."
        />

        <div className="mt-10 flex flex-col gap-5">
          {evidence.map((shot, index) => (
            <Reveal key={shot.id} delay={index === 0 ? 0 : 0.03}>
              <figure className="grid min-w-0 gap-4 rounded-xl border border-border bg-card/40 p-3 transition-colors duration-300 hover:bg-card/60 lg:grid-cols-[1.55fr_1fr] lg:items-start lg:gap-6 lg:p-4">
                <Dialog>
                  <DialogTrigger
                    className="block w-full cursor-zoom-in text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
                    aria-label={`Enlarge: ${shot.title}`}
                  >
                    <div className="group relative overflow-hidden rounded-lg border border-border bg-[#0d1117]">
                      <Image
                        src={shot.src}
                        alt={`Terminal capture: ${shot.title}. ${shot.caption}`}
                        width={shot.width}
                        height={shot.height}
                        sizes="(min-width: 1024px) 640px, 100vw"
                        className="h-auto w-full"
                      />
                      <span className="pointer-events-none absolute right-2.5 bottom-2.5 inline-flex items-center gap-1.5 rounded-md border border-white/10 bg-black/65 px-2 py-1 font-mono text-[10px] text-white/75 opacity-0 backdrop-blur transition-opacity duration-200 group-hover:opacity-100 group-focus-visible:opacity-100">
                        <Expand className="size-3" aria-hidden="true" />
                        enlarge
                      </span>
                    </div>
                  </DialogTrigger>
                  <DialogContent
                    showCloseButton={false}
                    className="max-w-[min(96vw,1400px)] gap-0 overflow-hidden border-border bg-[#0b0f14] p-0"
                  >
                    <div className="flex items-center justify-between gap-4 border-b border-border px-4 py-2.5">
                      <DialogTitle className="font-mono text-xs font-normal text-muted-foreground">
                        {shot.id} — {shot.title}
                      </DialogTitle>
                      <DialogClose
                        aria-label="Close image"
                        className="inline-flex size-7 cursor-pointer items-center justify-center rounded-md border border-border text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                      >
                        <X className="size-4" aria-hidden="true" />
                      </DialogClose>
                    </div>
                    <div className="max-h-[82vh] overflow-auto bg-[#0d1117] p-2">
                      <Image
                        src={shot.src}
                        alt={`Terminal capture, full size: ${shot.title}`}
                        width={shot.width}
                        height={shot.height}
                        sizes="96vw"
                        className="h-auto w-full"
                      />
                    </div>
                  </DialogContent>
                </Dialog>

                <figcaption className="flex flex-col px-1 py-1 lg:pt-2">
                  <span className="font-mono text-[11px] tracking-[0.06em] text-brand">
                    {shot.id}
                  </span>
                  <h3 className="mt-2 text-[15px] font-medium leading-snug text-foreground">
                    {shot.title}
                  </h3>
                  <p className="mt-2 text-[13px] leading-relaxed text-muted-foreground">
                    {shot.caption}
                  </p>
                </figcaption>
              </figure>
            </Reveal>
          ))}
        </div>

        <Reveal className="mt-6">
          <div className="rounded-xl border border-border bg-card/40 p-5">
            <h3 className="font-mono text-[11px] tracking-[0.06em] text-muted-foreground uppercase">
              What this run does not show
            </h3>
            <p className="mt-2 max-w-3xl text-sm leading-relaxed text-muted-foreground">
              Messaging between sessions was exercised in this run but not recorded.{" "}
              <span className="font-mono text-[13px] text-foreground/85">SendMessage</span> went
              both ways, replies crossed the mesh, and a remote session wrote a file at a
              foreground session&rsquo;s request; only spawning, the session lists and the mesh
              state were saved as screenshots. Recorded runs of the messaging are planned for a
              later release. The gateway in front of that run also rejected fields Claude Code sends, so a
              small shim sat in front of it, and a reply sometimes needed several attempts.
            </p>
          </div>
        </Reveal>
      </div>
    </section>
  );
}
