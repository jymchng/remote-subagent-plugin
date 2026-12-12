import { SectionHeading } from "@/components/section-heading";
import { Reveal } from "@/components/reveal";
import { limits } from "@/lib/site-data";
import { ArrowUpRight, KeyRound, TriangleAlert } from "lucide-react";

// 0 Linux, 1 every-to-every, 2 flat trust (shown in the card), 3 perf, 4 messaging not recorded,
// 5 pacing, 6 no review.
const cards = [limits[0], limits[1], limits[3], limits[4]];
const footnotes = [
  { title: limits[5].title, body: limits[5].body },
  { title: limits[6].title, body: limits[6].body },
  {
    title: "No hosted service",
    body: "Nothing leaves your machines except the Claude Code traffic you already send. There is no account, no control plane and no telemetry.",
  },
];

export function Limits() {
  return (
    <section id="limits" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="Limits & trust"
          title="What it does not do, and what it assumes of you."
          description="A mesh is a flat group of machines that fully trust each other. The honest shape of that is worth reading before you join one."
        />

        <div className="mt-10 grid gap-4 lg:grid-cols-[1.1fr_0.9fr]">
          <div className="grid gap-4 sm:grid-cols-2">
            {cards.map((item, index) => (
              <Reveal key={item.title} delay={index * 0.03}>
                <div className="flex h-full flex-col rounded-xl border border-border bg-card/40 p-5">
                  <div className="flex items-start gap-2.5">
                    <TriangleAlert
                      className="mt-0.5 size-4 shrink-0 text-signal-warn"
                      aria-hidden="true"
                    />
                    <h3 className="text-sm font-medium leading-snug text-foreground">
                      {item.title}
                    </h3>
                  </div>
                  <p className="mt-2 text-[13px] leading-relaxed text-muted-foreground">
                    {item.body}
                  </p>
                </div>
              </Reveal>
            ))}
          </div>

          <Reveal delay={0.08}>
            <div className="flex h-full flex-col rounded-xl border border-brand/25 bg-brand/[0.045] p-6">
              <span className="inline-flex size-9 items-center justify-center rounded-lg bg-brand/12 text-brand ring-1 ring-brand/25">
                <KeyRound className="size-4.5" aria-hidden="true" />
              </span>
              <h3 className="mt-4 text-base font-semibold tracking-tight text-foreground">
                Remote code execution by design
              </h3>
              <p className="mt-2.5 text-sm leading-relaxed text-muted-foreground">
                Membership of the mesh is the only gate. Machines authenticate each other with
                mutual TLS under the mesh&rsquo;s own CA and join with a short-lived, single-use
                token. But every member can make every other member run{" "}
                <code className="font-mono text-[12.5px] text-foreground/90">claude</code> with an
                arbitrary prompt in auto permission mode.
              </p>
              <p className="mt-3 text-sm leading-relaxed text-muted-foreground">
                Add only machines you trust equally, and keep{" "}
                <code className="font-mono text-[12.5px] text-foreground/90">~/.rsap</code>{" "}
                private: it holds the machine&rsquo;s key and, on the first machine, the CA key.
              </p>
              <div className="mt-auto pt-6">
                <a
                  href="https://github.com/jymchng/remote-subagent-plugin/blob/main/prds/22-security-model.md"
                  className="inline-flex items-center gap-1.5 text-sm font-medium text-brand transition-colors hover:text-brand/80 focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                >
                  Read the security model
                  <ArrowUpRight className="size-4" aria-hidden="true" />
                </a>
              </div>
            </div>
          </Reveal>
        </div>

        <Reveal className="mt-4">
          <div className="grid gap-5 rounded-xl border border-border bg-card/40 p-5 sm:grid-cols-3 sm:gap-8">
            {footnotes.map((item) => (
              <div key={item.title}>
                <h3 className="text-sm font-medium text-foreground">{item.title}</h3>
                <p className="mt-1.5 text-[13px] leading-relaxed text-muted-foreground">
                  {item.body}
                </p>
              </div>
            ))}
          </div>
        </Reveal>
      </div>
    </section>
  );
}
