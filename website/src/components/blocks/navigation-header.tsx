"use client";

import * as React from "react";
import { Menu, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

export interface NavLink {
  label: string;
  href: string;
  active?: boolean;
}

export interface NavigationHeaderProps {
  brand: string;
  links: NavLink[];
  /** Primary action shown at the end of the header. */
  action?: { label: string; href: string };
  className?: string;
}

/**
 * CPNUI's navigation-header block, with the theme tokens of this site. The mobile menu
 * reports its state and both landmarks have their own labels.
 */
function NavigationHeader({ brand, links, action, className }: NavigationHeaderProps) {
  const [open, setOpen] = React.useState(false);
  const [scrolled, setScrolled] = React.useState(false);
  const menuId = React.useId();

  React.useEffect(() => {
    const onScroll = () => setScrolled(window.scrollY > 8);
    onScroll();
    window.addEventListener("scroll", onScroll, { passive: true });
    return () => window.removeEventListener("scroll", onScroll);
  }, []);

  return (
    <header
      className={cn(
        "sticky top-0 z-50 w-full border-b border-transparent transition-colors duration-300",
        scrolled && "border-border bg-background/85 backdrop-blur-md",
        className,
      )}
    >
      <div className="mx-auto flex h-16 max-w-6xl items-center justify-between gap-4 px-5">
        <a
          href="#top"
          className="inline-flex items-center gap-2 rounded-sm font-mono text-sm font-semibold tracking-tight focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
        >
          <span aria-hidden="true" className="grid size-1.5 place-items-center rounded-full bg-brand" />
          {brand}
        </a>
        <nav aria-label="Main" className="hidden items-center gap-7 md:flex">
          {links.map((link) => (
            <a
              key={link.href}
              href={link.href}
              aria-current={link.active ? "page" : undefined}
              className={cn(
                "text-sm text-muted-foreground transition-colors duration-200 hover:text-foreground focus-visible:rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                link.active && "font-medium text-foreground",
              )}
            >
              {link.label}
            </a>
          ))}
        </nav>
        <div className="flex items-center gap-2">
          {action ? (
            <Button
              size="sm"
              className="hidden rounded-md bg-primary text-primary-foreground hover:bg-primary/85 focus-visible:ring-2 md:inline-flex"
              render={<a href={action.href} />}
            >
              {action.label}
            </Button>
          ) : null}
          <button
            type="button"
            className="inline-flex size-9 cursor-pointer items-center justify-center rounded-md border border-border bg-secondary/50 text-foreground transition-colors hover:bg-secondary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:hidden"
            aria-expanded={open}
            aria-controls={menuId}
            aria-label={open ? "Close menu" : "Open menu"}
            onClick={() => setOpen((value) => !value)}
          >
            {open ? <X className="size-4" /> : <Menu className="size-4" />}
          </button>
        </div>
      </div>
      <nav
        id={menuId}
        aria-label="Mobile"
        hidden={!open}
        className="space-y-1 border-t border-border bg-background/95 px-5 py-3 backdrop-blur-md md:hidden"
      >
        {links.map((link) => (
          <a
            key={link.href}
            href={link.href}
            onClick={() => setOpen(false)}
            className="block rounded-md px-2 py-2.5 text-sm text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground"
          >
            {link.label}
          </a>
        ))}
        {action ? (
          <Button
            className="mt-2 w-full rounded-md bg-primary text-primary-foreground"
            render={<a href={action.href} onClick={() => setOpen(false)} />}
          >
            {action.label}
          </Button>
        ) : null}
      </nav>
    </header>
  );
}

export { NavigationHeader };
