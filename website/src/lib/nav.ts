export const REPO = "https://github.com/jymchng/remote-subagent-plugin";

/** Where a reader goes next. Shown at the end of the page and in the footer. */
export const nextSteps = [
  {
    title: "Install in two commands",
    body: "The installer for the first machine, and the command it prints for every other one.",
    href: "/#install",
    label: "Install",
    external: false,
  },
  {
    title: "The recorded run",
    body: "Five terminal captures from two hosts: spawning, session lists, mesh state and a remote write.",
    href: "/#evidence",
    label: "Evidence",
    external: false,
  },
  {
    title: "Read the security model",
    body: "Membership is the only gate, and every member can run code on every other. The design record says so plainly.",
    href: `${REPO}/blob/main/prds/22-security-model.md`,
    label: "prds/22-security-model.md",
    external: true,
  },
  {
    title: "Known limits",
    body: "What was not tested, which performance targets were missed, and why messaging has no recording yet.",
    href: "/#limits",
    label: "Limits",
    external: false,
  },
] as const;
