import Link from "next/link";
import { ArrowUpRight } from "lucide-react";
import { SectionHeading } from "@/components/section-heading";
import { Reveal } from "@/components/reveal";
import { nextSteps } from "@/lib/nav";

/**
 * Internal links with descriptive text. They give a crawler (and a reader) a path from the
 * top of the page to each section without relying on anchors in the navigation alone.
 */
export function KeepReading() {
  return (
    <section aria-labelledby="reading-title" className="border-b border-border py-16 sm:py-20">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="Keep reading"
          title="Where to go next."
          id="reading-title"
          description="The repository is the source of truth for everything on this page."
        />
        <ul className="mt-8 grid gap-3 sm:grid-cols-2">
          {nextSteps.map((step, index) => (
            <li key={step.title}>
              <Reveal delay={index * 0.03} className="h-full">
                <Link
                  href={step.href}
                  className="group flex h-full flex-col rounded-xl border border-border bg-card/40 p-5 transition-colors duration-200 hover:border-border/80 hover:bg-card/70 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
                  {...(step.external
                    ? { target: "_blank", rel: "noreferrer noopener" }
                    : {})}
                >
                  <span className="flex items-start justify-between gap-3">
                    <span className="text-[15px] font-medium text-foreground">{step.title}</span>
                    <ArrowUpRight
                      className="mt-0.5 size-4 shrink-0 text-muted-foreground transition-colors group-hover:text-brand"
                      aria-hidden="true"
                    />
                  </span>
                  <span className="mt-2 text-[13px] leading-relaxed text-muted-foreground">
                    {step.body}
                  </span>
                  <span className="mt-3 font-mono text-[11px] text-brand">{step.label}</span>
                </Link>
              </Reveal>
            </li>
          ))}
        </ul>
      </div>
    </section>
  );
}
