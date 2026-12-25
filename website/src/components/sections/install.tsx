import type { ReactNode } from "react";
import { SectionHeading } from "@/components/section-heading";
import { CommandLine } from "@/components/command-line";
import { installOne, installTwo, installUnattended } from "@/lib/site-data";

const Code = ({ children }: { children: ReactNode }) => (
  <code className="font-mono text-[0.88em] text-foreground/90">{children}</code>
);

const steps: { title: string; body: ReactNode; code?: string }[] = [
  {
    title: "Install on the first machine",
    body: "It asks for a name and for the address the other machines use, then prints the command for the next one.",
    code: installOne,
  },
  {
    title: "Paste the printed command on every other machine",
    body: "It carries a short-lived, single-use join token. The machine joins and links to the others.",
    code: installTwo,
  },
  {
    title: "Start Claude anywhere",
    body: (
      <>
        Run <Code>claude</Code> on any machine. The plugin tells Claude which machines exist, their free memory and disk,
        and the live sessions. Ask for what you want in plain language.
      </>
    ),
  },
];

const notes: { title: string; body: ReactNode; code?: string }[] = [
  {
    title: "What you need",
    body: (
      <>
        Linux on amd64 or arm64, <Code>curl</Code>, and Claude Code installed and signed in. On macOS only the install and
        the daemon are tested; Windows is not supported. The first machine accepts connections on TCP <Code>7777</Code>{" "}
        and, for joining, <Code>7778</Code>.
      </>
    ),
  },
  {
    title: "Install without questions",
    body: (
      <>
        For scripts. Add <Code>--version vX.Y.Z</Code> to pin a release.
      </>
    ),
    code: installUnattended,
  },
  {
    title: "Uninstall",
    body: (
      <>
        Removes the binary, the service and the plugin. <Code>--purge</Code> also deletes the machine&rsquo;s identity in{" "}
        <Code>~/.rsap</Code>.
      </>
    ),
    code: "rsap uninstall --purge",
  },
];

/** Inside the panel a command is a dark inset, without a border of its own. */
const inset = "border-transparent bg-black/45";

export function Install() {
  return (
    <section id="install" className="border-b border-border py-20 sm:py-24">
      <div className="mx-auto max-w-6xl px-5">
        <SectionHeading
          title="Two commands to a working mesh."
          description="The script downloads a signed release, checks its SHA-256 (and its signature if cosign is installed), and sets up the plugin and the service. After that, every machine can do everything."
        />

        <div className="mt-10 grid min-w-0 grid-cols-1 overflow-hidden rounded-2xl border border-foreground/12 bg-card lg:grid-cols-[minmax(0,1.5fr)_minmax(0,1fr)]">
          <ol className="min-w-0 divide-y divide-foreground/8">
            {steps.map((step, index) => (
              <li key={step.title} className="grid grid-cols-[1.5rem_minmax(0,1fr)] gap-x-3 p-5 sm:gap-x-4 sm:p-8">
                <span aria-hidden="true" className="text-lg leading-snug font-medium text-brand tabular-nums">
                  {index + 1}
                </span>
                <div className="min-w-0">
                  <h3 className="text-lg leading-snug font-medium text-foreground">{step.title}</h3>
                  <p className="mt-2 text-[15px] leading-relaxed text-muted-foreground">{step.body}</p>
                  {step.code ? <CommandLine code={step.code} label={step.title} className={`mt-5 ${inset}`} /> : null}
                </div>
              </li>
            ))}
          </ol>

          <div className="min-w-0 divide-y divide-foreground/8 border-t border-foreground/8 bg-foreground/[0.025] lg:border-t-0 lg:border-l">
            {notes.map((note) => (
              <div key={note.title} className="p-5 sm:p-8">
                <h3 className="text-base font-medium text-foreground">{note.title}</h3>
                <p className="mt-2 text-[15px] leading-relaxed text-muted-foreground">{note.body}</p>
                {note.code ? <CommandLine code={note.code} label={note.title} className={`mt-4 ${inset}`} /> : null}
              </div>
            ))}
          </div>
        </div>
      </div>
    </section>
  );
}
