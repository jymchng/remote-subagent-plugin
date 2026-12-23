import { Reveal } from "@/components/reveal";
import { SectionHeading } from "@/components/section-heading";
import { TerminalPlayer, type Recording } from "@/components/terminal-player";
import { recordings } from "@/lib/site-data";
import install from "@/recordings/install.json";
import message from "@/recordings/message.json";
import move from "@/recordings/move.json";
import spawn from "@/recordings/spawn.json";

const data: Record<(typeof recordings)[number]["id"], Recording> = { install, spawn, message, move };

export function Recordings() {
  return (
    <section id="recordings" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="Recorded"
          title="Watch it run on two hosts, linked by SSH alone."
          description="Real terminals with Claude Code 2.1.357 and 2.1.336: a workstation that runs laptop, desk and studio, and a cloud VM that runs cloud and gpu1. gpu1 has no RSAP installed. Pauses are shortened, paths are renamed and the join token is covered; nothing else is edited."
        />
        <div className="mt-10 flex flex-col gap-5">
          {recordings.map((item, i) => (
            <Reveal key={item.id} delay={i === 0 ? 0 : 0.03}>
              <figure className="grid min-w-0 grid-cols-1 gap-4 rounded-xl border border-border bg-card/40 p-3 lg:grid-cols-[1.9fr_1fr] lg:items-start lg:gap-6 lg:p-4">
                <div className="min-w-0">
                  <TerminalPlayer recording={data[item.id]} title={item.terminal} label={item.title} />
                </div>
                <figcaption className="px-1 py-1 lg:pt-2">
                  <h3 className="text-[15px] font-medium leading-snug text-foreground">{item.title}</h3>
                  <p className="mt-2 text-[13px] leading-relaxed text-muted-foreground">{item.caption}</p>
                </figcaption>
              </figure>
            </Reveal>
          ))}
        </div>
        <Reveal className="mt-6">
          <p className="max-w-3xl text-sm leading-relaxed text-muted-foreground">
            In the same run a session on each of laptop, desk, cloud and gpu1 wrote to the other three, and all twelve
            directions arrived. Release 2.10.1 failed that test: desk and gpu1 never got each other&rsquo;s messages.
            2.10.2 fixes it, and these recordings were made with the fix, except the install, which shows 2.10.1.
          </p>
        </Reveal>
      </div>
    </section>
  );
}
