import { SectionHeading } from "@/components/section-heading";
import { limits } from "@/lib/site-data";
import { SITE } from "@/lib/site";

const rows = [
  // "Trust is flat by design" has the panel of its own.
  ...limits.filter((item) => item.title !== "Trust is flat by design"),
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
          title="What to know before you join a machine."
          description="A mesh is a flat group of machines that fully trust each other."
        />

        <div className="mt-10 grid gap-10 lg:grid-cols-[minmax(0,0.85fr)_minmax(0,1fr)] lg:gap-16">
          <div className="self-start rounded-xl border border-brand/40 bg-brand/[0.06] p-6 sm:p-8 lg:sticky lg:top-24">
            <h3 className="text-xl font-semibold tracking-tight text-foreground">Remote code execution by design</h3>
            <p className="mt-3 text-[15px] leading-relaxed text-foreground/85">
              Every member can make every other member run{" "}
              <code className="font-mono text-[13.5px] text-foreground">claude</code> with an arbitrary prompt in auto
              permission mode. Membership of the mesh is the only gate: machines authenticate each other with mutual TLS
              under the mesh&rsquo;s own CA and join with a short-lived, single-use token.
            </p>
            <p className="mt-3 text-[15px] leading-relaxed text-foreground/85">
              Add only machines you trust equally, and keep{" "}
              <code className="font-mono text-[13.5px] text-foreground">~/.rsap</code> private: it holds the
              machine&rsquo;s key and, on the first machine, the CA key.
            </p>
            <a
              href={`${SITE.repo}/blob/main/prds/22-security-model.md`}
              className="mt-5 inline-block text-[15px] font-medium text-brand underline underline-offset-4 transition-colors hover:text-brand/80 focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            >
              Read the security model
            </a>
          </div>

          <dl className="space-y-7">
            {rows.map((item) => (
              <div key={item.title}>
                <dt className="text-base font-medium text-foreground">{item.title}</dt>
                <dd className="mt-1.5 text-[15px] leading-relaxed text-muted-foreground">{item.body}</dd>
              </div>
            ))}
          </dl>
        </div>
      </div>
    </section>
  );
}
