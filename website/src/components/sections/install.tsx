import type { ReactNode } from "react";
import { CopyButton } from "@/components/ui/copy-button";
import { SectionHeading } from "@/components/section-heading";
import { Reveal } from "@/components/reveal";
import { CommandLine } from "@/components/command-line";
import { installOne, installTwo } from "@/lib/site-data";

type Step = {
  n: string;
  title: string;
  body: ReactNode;
  code?: string;
  codeLabel?: string;
};

const steps: Step[] = [
  {
    n: "01",
    title: "Open two ports on the first machine",
    body: (
      <>
        TCP <code className="font-mono text-[13px] text-foreground/90">7777</code> for mesh links
        and <code className="font-mono text-[13px] text-foreground/90">7778</code> for joins. You
        need <code className="font-mono text-[13px] text-foreground/90">curl</code> and{" "}
        <code className="font-mono text-[13px] text-foreground/90">claude</code> on every machine.
      </>
    ),
  },
  {
    n: "02",
    title: "Install on the first machine",
    body: "It downloads a signed release, verifies the SHA-256 and the cosign signature when cosign is installed, creates the mesh, installs the plugin and starts the daemon. It prints the command for the next machine.",
    code: installOne,
    codeLabel: "Install on the first machine",
  },
  {
    n: "03",
    title: "Paste that command on every other machine",
    body: "It carries a short-lived, single-use join token. The machine joins, links to the others, and prints no secret of its own.",
    code: installTwo,
    codeLabel: "Join a second machine",
  },
  {
    n: "04",
    title: "Start claude anywhere",
    body: (
      <>
        Run <code className="font-mono text-[13px] text-foreground/90">claude</code> on any
        machine. The SessionStart hook tells the model which machines exist, their RAM and disk,
        and the live sessions. Ask for what you want in plain language.
      </>
    ),
  },
];

export function Install() {
  return (
    <section id="install" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          eyebrow="Install"
          title="Two commands to a working mesh."
          description="Each machine gets the same binary. The first one holds the mesh's CA and hands out join tokens; after that, every machine can do everything."
        />

        <div className="mt-10 grid min-w-0 grid-cols-1 gap-10 lg:grid-cols-[1.15fr_0.85fr] lg:gap-14">
          <ol className="relative min-w-0 space-y-8 border-l border-border pl-6 sm:pl-8">
            {steps.map((step, index) => (
              <li key={step.n} className="relative">
                <Reveal delay={index * 0.05}>
                  <span
                    aria-hidden="true"
                    className="absolute top-1.5 -left-[calc(1.5rem+5px)] size-2.5 rounded-full border border-brand/50 bg-background sm:-left-[calc(2rem+5px)]"
                  >
                    <span className="absolute inset-[3px] rounded-full bg-brand" />
                  </span>
                  <div className="flex items-baseline gap-3">
                    <span className="font-mono text-[11px] text-brand">{step.n}</span>
                    <h3 className="text-[15px] font-medium text-foreground">{step.title}</h3>
                  </div>
                  <p className="mt-2 text-sm leading-relaxed text-muted-foreground">
                    {step.body}
                  </p>
                  {step.code ? (
                    <div className="mt-4">
                      <CommandLine code={step.code} label={step.codeLabel ?? step.title} />
                    </div>
                  ) : null}
                </Reveal>
              </li>
            ))}
          </ol>

          <Reveal delay={0.1} className="min-w-0">
            <aside className="sticky top-24 space-y-4">
              <div className="rounded-xl border border-border bg-card/50 p-5">
                <h3 className="font-mono text-[11px] tracking-[0.06em] text-muted-foreground uppercase">
                  Pin a release
                </h3>
                <p className="mt-2 text-sm leading-relaxed text-muted-foreground">
                  Add <code className="font-mono text-[12.5px] text-foreground/90">--version vX.Y.Z</code>{" "}
                  to either command to take a release other than the latest. A tag with a suffix
                  such as <code className="font-mono text-[12.5px] text-foreground/90">-rc3</code>{" "}
                  is a pre-release, so it needs the flag.
                </p>
                <div className="mt-3">
                  <CommandLine
                    code="rsap upgrade --version vX.Y.Z"
                    label="Pin a release when upgrading"
                  />
                </div>
              </div>

              <div className="rounded-xl border border-border bg-card/50 p-5">
                <h3 className="font-mono text-[11px] tracking-[0.06em] text-muted-foreground uppercase">
                  Requirements
                </h3>
                <ul className="mt-3 space-y-2 text-sm leading-relaxed text-muted-foreground">
                  <li className="flex gap-2.5">
                    <span aria-hidden="true" className="mt-[7px] size-1 shrink-0 rounded-full bg-brand" />
                    Linux, amd64 or arm64. On macOS only the install and the daemon are tested; Windows is not supported.
                  </li>
                  <li className="flex gap-2.5">
                    <span aria-hidden="true" className="mt-[7px] size-1 shrink-0 rounded-full bg-brand" />
                    <span>
                      <code className="font-mono text-[12.5px] text-foreground/90">curl</code> on
                      every machine, and Claude Code installed and signed in.
                    </span>
                  </li>
                  <li className="flex gap-2.5">
                    <span aria-hidden="true" className="mt-[7px] size-1 shrink-0 rounded-full bg-brand" />
                    A static binary from a signed release. Nothing to compile.
                  </li>
                </ul>
              </div>

              <div className="rounded-xl border border-border bg-card/50 p-5">
                <h3 className="font-mono text-[11px] tracking-[0.06em] text-muted-foreground uppercase">
                  Uninstall
                </h3>
                <p className="mt-2 text-sm leading-relaxed text-muted-foreground">
                  One command removes the binary, the service and the plugin. Add{" "}
                  <code className="font-mono text-[12.5px] text-foreground/90">--purge</code> to
                  delete the machine&rsquo;s identity in{" "}
                  <code className="font-mono text-[12.5px] text-foreground/90">~/.rsap</code> too.
                </p>
                <div className="mt-3 flex items-center justify-between gap-3 rounded-lg border border-border bg-[#070a0e] px-3 py-2">
                  <code className="font-mono text-[12.5px] text-foreground/90">
                    rsap uninstall --purge
                  </code>
                  <CopyButton value="rsap uninstall --purge" label="Copy" />
                </div>
              </div>
            </aside>
          </Reveal>
        </div>
      </div>
    </section>
  );
}
