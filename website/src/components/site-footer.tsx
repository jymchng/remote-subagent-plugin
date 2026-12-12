import Link from "next/link";
import { BrandMark } from "@/components/brand-mark";

export function SiteFooter() {
  return (
    <footer className="border-t border-border">
      <div className="mx-auto flex max-w-6xl flex-col gap-8 px-5 py-10 sm:flex-row sm:items-start sm:justify-between">
        <div className="flex max-w-md flex-col gap-3">
          <BrandMark />
          <p className="text-sm leading-relaxed text-muted-foreground">
            One static Go binary per machine. Claude Code sessions across the mesh, addressed with{" "}
            <code className="font-mono text-xs text-foreground/90">uds:</code> and messaged with
            the tool Claude Code already has.
          </p>
        </div>
        <nav aria-label="Footer" className="flex flex-wrap gap-x-6 gap-y-2 text-sm text-muted-foreground">
          <Link
            href="#install"
            className="transition-colors hover:text-foreground focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            Install
          </Link>
          <Link
            href="#limits"
            className="transition-colors hover:text-foreground focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            Limits
          </Link>
          <a
            href="https://github.com/jymchng/remote-subagent-plugin"
            className="transition-colors hover:text-foreground focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            Source
          </a>
          <a
            href="https://github.com/jymchng/remote-subagent-plugin/blob/main/CHANGELOG.md"
            className="transition-colors hover:text-foreground focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            Changelog
          </a>
          <a
            href="https://github.com/jymchng/remote-subagent-plugin/blob/main/LICENSE"
            className="transition-colors hover:text-foreground focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            MIT
          </a>
        </nav>
      </div>
    </footer>
  );
}
