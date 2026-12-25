import { SectionHeading } from "@/components/section-heading";
import { commands } from "@/lib/site-data";

export function Commands() {
  return (
    <section id="commands" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          title="Claude does it for you, or you type it."
          description="The plugin tells Claude what exists and how to call it. Every action is also a plain command, so a terminal without Claude Code can inspect or drive the same mesh."
        />
        <dl className="mt-10 min-w-0 border-t border-border">
          {commands.map((row) => (
            <div
              key={row.command}
              className="grid min-w-0 gap-1.5 border-b border-border py-4 md:grid-cols-[minmax(0,0.85fr)_minmax(0,1fr)] md:items-baseline md:gap-10"
            >
              <dt className="min-w-0">
                <code className="font-mono text-sm leading-relaxed break-words text-foreground">{row.command}</code>
              </dt>
              <dd className="min-w-0 text-[15px] leading-relaxed text-muted-foreground">{row.purpose}</dd>
            </div>
          ))}
        </dl>
      </div>
    </section>
  );
}
