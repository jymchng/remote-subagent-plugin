import Link from "next/link";
import { BrandMark } from "@/components/brand-mark";
import { SITE } from "@/lib/site";

const siteLinks = [
  { label: "How it works", href: "/#how-it-works" },
  { label: "Commands", href: "/#commands" },
  { label: "Evidence", href: "/#evidence" },
  { label: "Install", href: "/#install" },
  { label: "Limits", href: "/#limits" },
  { label: "Questions", href: "/#questions" },
];

const repoLinks = [
  { label: "Source", href: SITE.repo },
  { label: "Design records", href: `${SITE.repo}/tree/main/prds` },
  { label: "Changelog", href: `${SITE.repo}/blob/main/CHANGELOG.md` },
  { label: "Releases", href: `${SITE.repo}/releases` },
  { label: "MIT licence", href: `${SITE.repo}/blob/main/LICENSE` },
];

const linkClass =
  "transition-colors hover:text-foreground focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring";

export function SiteFooter() {
  return (
    <footer className="border-t border-border">
      <div className="mx-auto grid max-w-6xl gap-10 px-5 py-12 sm:grid-cols-[1.4fr_1fr_1fr]">
        <div className="flex max-w-md flex-col gap-3">
          <BrandMark />
          <p className="text-sm leading-relaxed text-muted-foreground">
            One static Go binary per machine. Claude Code sessions across the mesh, addressed with{" "}
            <code className="font-mono text-xs text-foreground/90">uds:</code> and messaged with
            the tool Claude Code already has.
          </p>
          <p className="font-mono text-[11px] text-muted-foreground">
            v{SITE.version} · {SITE.license}
          </p>
        </div>
        <nav aria-label="Page sections">
          <h2 className="font-mono text-[11px] tracking-[0.06em] text-muted-foreground uppercase">
            On this page
          </h2>
          <ul className="mt-3 flex flex-col gap-2 text-sm text-muted-foreground">
            {siteLinks.map((link) => (
              <li key={link.href}>
                <Link href={link.href} className={linkClass}>
                  {link.label}
                </Link>
              </li>
            ))}
          </ul>
        </nav>
        <nav aria-label="Repository">
          <h2 className="font-mono text-[11px] tracking-[0.06em] text-muted-foreground uppercase">
            Repository
          </h2>
          <ul className="mt-3 flex flex-col gap-2 text-sm text-muted-foreground">
            {repoLinks.map((link) => (
              <li key={link.href}>
                <a
                  href={link.href}
                  target="_blank"
                  rel="noreferrer noopener"
                  className={linkClass}
                >
                  {link.label}
                </a>
              </li>
            ))}
          </ul>
        </nav>
      </div>
    </footer>
  );
}
