import { Reveal } from "@/components/reveal";
import { SectionHeading } from "@/components/section-heading";
import { TerminalPlayer, type Recording } from "@/components/terminal-player";
import { recordings } from "@/lib/site-data";
import everyone from "@/recordings/everyone.json";
import install from "@/recordings/install.json";
import message from "@/recordings/message.json";
import move from "@/recordings/move.json";
import spawn from "@/recordings/spawn.json";

const data: Record<(typeof recordings)[number]["id"], Recording> = { install, spawn, everyone, message, move };

export function Recordings() {
  return (
    <section id="recordings" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="Recorded"
          title="Watch it run on real computers."
          description="Real terminals with Claude Code 2.1.357 and 2.1.336. The second and third use four computers: a workstation, a cloud VM and two GitHub Codespaces. The others use the workstation and the cloud VM. Pauses are shortened, paths are renamed and the join token is covered; nothing else is edited."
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
            On the four computers all 56 directions arrived, each once. In two bursts of 30 messages the daemon in the
            middle was killed, and in a third a Codespace lost its connection for 25 seconds: every message still arrived
            once and in order. Release 2.10.1 failed a smaller version of this test, where two of twelve directions never
            arrived. 2.10.2 fixes that. The install recording shows 2.10.1; the others were made with the fix.
          </p>
        </Reveal>
      </div>
    </section>
  );
}
