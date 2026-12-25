"use client";

import { Tabs } from "@base-ui/react/tabs";
import { SectionHeading } from "@/components/section-heading";
import { TerminalPlayer, type Recording } from "@/components/terminal-player";
import { recordings } from "@/lib/site-data";
import install from "@/recordings/install.json";
import message from "@/recordings/message.json";
import move from "@/recordings/move.json";
import spawn from "@/recordings/spawn.json";

const data: Record<(typeof recordings)[number]["id"], Recording> = { spawn, message, move, install };

export function Recordings() {
  return (
    <section id="recordings" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          title="Start a session, message it, move it."
          description="Real terminals with Claude Code 2.1.357 and 2.1.336. Played at twice the speed. Pauses are shortened, paths are renamed and the join token is covered; nothing else is edited."
        />
        <Tabs.Root defaultValue={recordings[0].id} className="mt-10">
          <Tabs.List aria-label="Recordings" className="grid grid-cols-2 gap-2 lg:grid-cols-4">
            {recordings.map((item) => (
              <Tabs.Tab
                key={item.id}
                value={item.id}
                className="min-h-11 cursor-pointer rounded-md border border-border px-4 py-2.5 text-left text-sm font-medium leading-snug text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring data-active:border-foreground/40 data-active:bg-secondary data-active:text-foreground"
              >
                {item.tab}
              </Tabs.Tab>
            ))}
          </Tabs.List>
          {recordings.map((item) => (
            <Tabs.Panel
              key={item.id}
              value={item.id}
              keepMounted
              className="mt-6 rounded-lg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            >
              <figure className="flex min-w-0 flex-col gap-5">
                <figcaption className="max-w-3xl">
                  <h3 className="text-lg font-medium leading-snug text-foreground">{item.title}</h3>
                  <p className="mt-1.5 text-[15px] leading-relaxed text-muted-foreground">{item.caption}</p>
                </figcaption>
                <TerminalPlayer recording={data[item.id]} title={item.terminal} label={item.title} resultFirst />
              </figure>
            </Tabs.Panel>
          ))}
        </Tabs.Root>
        <p className="mt-8 max-w-3xl text-sm leading-relaxed text-muted-foreground">
          In the run at the top of this page all 56 directions arrived, each once. In two bursts of 30 messages the daemon
          in the middle was killed, and in a third a Codespace lost its connection for 25 seconds: every message still
          arrived once and in order. Release 2.10.1 failed a smaller version of this test, where two of twelve directions
          never arrived. 2.10.2 fixes that. The recording of a machine joining shows 2.10.1; the others were made with the
          fix.
        </p>
      </div>
    </section>
  );
}
