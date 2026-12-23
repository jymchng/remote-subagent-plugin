import { SectionHeading } from "@/components/section-heading";
import { Reveal } from "@/components/reveal";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion";
import { faq } from "@/lib/site-data";
import { GitBranch, RadioTower, ShieldCheck, Waypoints } from "lucide-react";

const design = [
  {
    icon: Waypoints,
    title: "Membership, not accounts",
    body: "A machine joins with a short-lived, single-use token signed by the mesh CA. Server certificates are issued under that CA, and every link is mutual TLS. There is no user directory or tenant model.",
  },
  {
    icon: RadioTower,
    title: "Gossip and failure detection",
    body: "Joiners learn only the seed, then machines gossip addresses until every machine links to every other. SWIM probes with indirect probes mark an unresponsive machine suspect, then dead, and learn when it comes back.",
  },
  {
    icon: GitBranch,
    title: "Relay when there is no direct link",
    body: "Messages, spawns and stops can cross up to two linked machines, and a message to an SSH host one more. Frames from a relayed machine are signed at the origin, so a relay cannot forge another machine's sessions.",
  },
  {
    icon: ShieldCheck,
    title: "Revocation that actually bites",
    body: "rsap mesh revoke writes a CA-signed list of names and certificate serials that gossips mesh-wide. Links to a revoked machine are closed and refused, and its old sessions show as orphaned.",
  },
];

export function Design() {
  return (
    <section id="design" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="Design notes"
          title="Small protocol, stated plainly."
          description="The interesting parts are the join, the link and the queue. Each one is documented in the repository's prds/ directory, including the parts that were not built."
        />

        <div className="mt-10 grid gap-4 sm:grid-cols-2">
          {design.map((item, index) => (
            <Reveal key={item.title} delay={index * 0.04}>
              <div className="flex h-full gap-4 rounded-xl border border-border bg-card/40 p-5">
                <span className="inline-flex size-9 shrink-0 items-center justify-center rounded-lg bg-secondary/70 text-brand ring-1 ring-border">
                  <item.icon className="size-4" aria-hidden="true" />
                </span>
                <div>
                  <h3 className="text-sm font-medium text-foreground">{item.title}</h3>
                  <p className="mt-1.5 text-[13px] leading-relaxed text-muted-foreground">
                    {item.body}
                  </p>
                </div>
              </div>
            </Reveal>
          ))}
        </div>

        <Reveal className="mt-14">
          <div id="questions" className="grid scroll-mt-24 gap-8 lg:grid-cols-[0.42fr_0.58fr] lg:gap-14">
            <div>
              <h2 className="text-xl font-semibold tracking-tight text-foreground">Questions</h2>
              <p className="mt-3 text-sm leading-relaxed text-muted-foreground">
                The answers here come from the code and the design records, not from a marketing
                page. Where something is untested, it says so.
              </p>
            </div>
            <Accordion multiple keepMounted className="w-full">
              {faq.map((item, index) => (
                <AccordionItem
                  key={item.q}
                  value={index}
                  className="border-border px-0"
                >
                  <AccordionTrigger className="py-4 text-left text-[14.5px] font-medium text-foreground hover:no-underline">
                    {item.q}
                  </AccordionTrigger>
                  <AccordionContent className="pb-4 text-sm leading-relaxed text-muted-foreground">
                    {item.a}
                  </AccordionContent>
                </AccordionItem>
              ))}
            </Accordion>
          </div>
        </Reveal>
      </div>
    </section>
  );
}
