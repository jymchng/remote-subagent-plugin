import { CommandLine } from "@/components/command-line";
import { Reveal } from "@/components/reveal";
import { ArrowRight } from "lucide-react";
import { REPO } from "@/lib/site-data";

export function FinalCta() {
  return (
    <section className="relative overflow-hidden">
      <div aria-hidden="true" className="pointer-events-none absolute inset-0 -z-10">
        <div className="grid-lines absolute inset-0 opacity-[0.22]" />
        <div className="absolute inset-x-0 bottom-0 h-64 glow-brand" />
      </div>
      <div className="mx-auto max-w-6xl px-5 py-20 sm:py-24">
        <Reveal>
          <div className="grid gap-10 rounded-2xl border border-border bg-card/50 p-7 sm:p-10 lg:grid-cols-[1fr_1fr] lg:items-center lg:gap-16">
            <div>
              <h2 className="text-2xl font-semibold tracking-[-0.025em] text-balance text-foreground sm:text-3xl">
                Add the machines you already trust. Let Claude use all of them.
              </h2>
              <p className="mt-3 max-w-md text-[15px] leading-relaxed text-muted-foreground">
                The whole thing is one static binary and a plugin, MIT licensed, with the design
                records and the test suite in the same repository.
              </p>
              <div className="mt-6 flex flex-wrap gap-3">
                <a
                  href={REPO}
                  className="inline-flex h-10 items-center gap-2 rounded-md bg-primary px-4 text-sm font-medium text-primary-foreground transition-colors duration-200 hover:bg-primary/85 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
                >
                  Source on GitHub
                  <ArrowRight className="size-4" aria-hidden="true" />
                </a>
                <a
                  href="#install"
                  className="inline-flex h-10 items-center rounded-md border border-border bg-secondary/40 px-4 text-sm font-medium text-foreground transition-colors duration-200 hover:bg-secondary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                >
                  Install steps
                </a>
              </div>
            </div>

            <div className="min-w-0">
              <div className="mb-2 flex items-center gap-2 font-mono text-[11px] tracking-[0.06em] text-muted-foreground uppercase">
                from a checkout
              </div>
              <CommandLine
                code="claude --plugin-dir /path/to/remote-subagent-plugin"
                label="Load the plugin from a checkout"
                className="bg-[#0a0f15]"
              />
              <p className="mt-2.5 text-xs leading-relaxed text-muted-foreground">
                Needs <code className="font-mono text-foreground/80">rsap</code> installed. Use it
                to work on the plugin itself; the installer is the normal path.
              </p>
            </div>
          </div>
        </Reveal>
      </div>
    </section>
  );
}
