"use client";

import Image from "next/image";
import { Tabs } from "@base-ui/react/tabs";
import { X } from "lucide-react";
import { SectionHeading } from "@/components/section-heading";
import { Dialog, DialogClose, DialogContent, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import { evidence } from "@/lib/site-data";

export function Evidence() {
  return (
    <section id="evidence" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          title="An earlier run on two machines, step by step."
          description="Two GitHub Codespaces, installed with the commands above and linked through tunnels; Claude Code 2.1.352. Each machine started sessions on the other, they messaged each other, and one built and tested an app."
        />

        <Tabs.Root
          defaultValue={evidence[0].id}
          orientation="vertical"
          className="mt-10 grid min-w-0 gap-6 lg:grid-cols-[minmax(0,2.1fr)_minmax(0,1fr)] lg:gap-10"
        >
          <div className="min-w-0">
            {evidence.map((shot) => (
              <Tabs.Panel
                key={shot.id}
                value={shot.id}
                keepMounted
                className="rounded-lg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
              >
                <figure>
                  <Dialog>
                    <DialogTrigger
                      className="block aspect-[1.46] w-full cursor-zoom-in overflow-hidden rounded-lg border border-border bg-[#0d1117] text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                      aria-label={`Enlarge: ${shot.title}`}
                    >
                      <Image
                        src={shot.src}
                        alt={`Terminal capture: ${shot.title}. ${shot.caption}`}
                        width={shot.width}
                        height={shot.height}
                        sizes="(min-width: 1024px) 740px, 100vw"
                        className="h-auto w-full"
                      />
                    </DialogTrigger>
                    <DialogContent
                      showCloseButton={false}
                      className="max-w-[min(96vw,1400px)] gap-0 overflow-hidden border-border bg-[#0b0f14] p-0 sm:max-w-[min(96vw,1400px)]"
                    >
                      <div className="flex items-center justify-between gap-4 border-b border-border px-4 py-2.5">
                        <DialogTitle className="text-sm font-medium text-foreground">{shot.title}</DialogTitle>
                        <DialogClose
                          aria-label="Close image"
                          className="inline-flex size-9 cursor-pointer items-center justify-center rounded-md border border-border text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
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
                          sizes="(max-width: 639px) 900px, 96vw"
                          className="h-auto w-full max-sm:w-[900px] max-sm:max-w-none"
                        />
                      </div>
                    </DialogContent>
                  </Dialog>
                  <figcaption className="mt-4 min-h-[7.5rem] max-w-2xl text-[15px] leading-relaxed text-muted-foreground lg:min-h-0">
                    {shot.caption} Select the image to read it at full size.
                  </figcaption>
                </figure>
              </Tabs.Panel>
            ))}
          </div>
          <Tabs.List aria-label="Steps of the run" className="flex min-w-0 flex-col self-start border-t border-border">
            {evidence.map((shot) => (
              <Tabs.Tab
                key={shot.id}
                value={shot.id}
                className="min-h-11 cursor-pointer border-b border-border px-3 py-2.5 text-left text-[15px] leading-snug text-muted-foreground transition-colors hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring data-active:bg-secondary data-active:text-foreground"
              >
                {shot.title}
              </Tabs.Tab>
            ))}
          </Tabs.List>
        </Tabs.Root>

        <h3 className="mt-10 text-base font-medium text-foreground">What this run does not show</h3>
        <p className="mt-2 max-w-3xl text-[15px] leading-relaxed text-muted-foreground">
          The two machines reached each other through tunnels on a third machine, not over a network of their own, and they
          ran in one region. Both were installed with release 2.2.0; the last three captures ran with the 2.3.0 fix that
          lets a started session answer messages in auto mode. Claude Code could not set up its &ldquo;idle
          subscription&rdquo; for an RSAP address: messages flow, but the sender is not told when the other session goes
          idle.
        </p>
      </div>
    </section>
  );
}
