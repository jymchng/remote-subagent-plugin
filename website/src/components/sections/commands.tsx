import { SectionHeading } from "@/components/section-heading";
import { Reveal } from "@/components/reveal";
import { MeshView } from "@/components/mesh-view";
import { commands } from "@/lib/site-data";

export function Commands() {
  return (
    <section id="commands" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="Commands"
          title="The model asks; you can always type it yourself."
          description="The plugin tells Claude what exists and how to call it. Every action is also a plain command, so a terminal without Claude Code can inspect or drive the same mesh."
        />

        <div className="mt-10 grid min-w-0 grid-cols-1 gap-8 lg:grid-cols-[1.3fr_0.7fr] lg:items-start lg:gap-12">
          <Reveal className="min-w-0">
            <dl className="min-w-0 overflow-hidden rounded-xl border border-border">
              {commands.map((row) => (
                <div
                  key={row.command}
                  className="grid min-w-0 gap-1.5 border-b border-border px-4 py-3.5 transition-colors last:border-b-0 hover:bg-card/40 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.15fr)] sm:items-baseline sm:gap-6 sm:px-5"
                >
                  <dt className="min-w-0">
                    <code className="font-mono text-[12.5px] leading-relaxed break-words text-foreground">
                      {row.command}
                    </code>
                  </dt>
                  <dd className="min-w-0 text-[13px] leading-relaxed text-muted-foreground sm:text-sm">
                    {row.purpose}
                  </dd>
                </div>
              ))}
            </dl>
            <p className="mt-4 font-mono text-[11px] leading-relaxed text-muted-foreground">
              plugin only, from a checkout:{" "}
              <span className="break-words text-foreground/80">
                claude --plugin-dir /path/to/remote-subagent-plugin
              </span>{" "}
              (needs rsap installed)
            </p>
          </Reveal>

          <Reveal delay={0.05} className="min-w-0">
            <MeshView />
          </Reveal>
        </div>
      </div>
    </section>
  );
}
