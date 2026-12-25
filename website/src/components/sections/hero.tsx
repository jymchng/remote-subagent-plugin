import { TerminalPlayer, type Recording } from "@/components/terminal-player";
import everyone from "@/recordings/everyone.json";

export function Hero() {
  return (
    <section id="top" className="border-b border-border">
      <div className="mx-auto max-w-6xl px-5 pt-14 pb-16 sm:pt-20 sm:pb-24">
        <h1 className="text-[min(2.1rem,10.5vw)] font-semibold leading-[1.06] tracking-[-0.03em] text-balance text-foreground sm:text-5xl lg:text-[4.25rem]">
          Claude Code sessions <br className="hidden sm:block" />
          on every machine you own.
        </h1>
        <div className="mt-6 flex flex-col gap-7 lg:flex-row lg:items-end lg:justify-between lg:gap-12">
          <p className="max-w-xl text-[17px] leading-relaxed text-pretty text-muted-foreground">
            RSAP is a Claude Code plugin that links your machines. Ask Claude to start a session on any of them, and
            the two can message each other.
          </p>
          <div className="flex shrink-0 flex-wrap items-center gap-3">
            <a
              href="#install"
              className="inline-flex h-11 items-center rounded-md bg-primary px-5 text-[15px] font-medium text-primary-foreground transition-colors duration-200 hover:bg-primary/85 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
            >
              Set up a mesh
            </a>
            <a
              href="#recordings"
              className="inline-flex h-11 items-center rounded-md border border-border px-5 text-[15px] font-medium text-foreground transition-colors duration-200 hover:bg-secondary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            >
              Watch the recordings
            </a>
          </div>
        </div>

        <figure className="mt-10 sm:mt-14">
          <TerminalPlayer
            recording={everyone as Recording}
            title="laptop"
            label="Eight machines, each writing to the other seven"
            resultFirst
          />
          <figcaption className="mt-4 max-w-3xl text-sm leading-relaxed text-muted-foreground">
            A real run at twice the speed: a Claude session on each of eight machines writes to the other seven. A tick means the message was
            found in the receiver&rsquo;s own transcript, from the right sender. The machines run on four computers, two on
            each.
          </figcaption>
        </figure>
      </div>
    </section>
  );
}
