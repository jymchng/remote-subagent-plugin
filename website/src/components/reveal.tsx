import type { CSSProperties, ReactNode } from "react";
import { cn } from "@/lib/utils";

/**
 * A quiet entrance for a block. It is CSS-only and runs on load, so the content is
 * present in the HTML and stays readable without JavaScript; the global reduced-motion
 * rule turns the animation off.
 */
export function Reveal({
  children,
  className,
  delay = 0,
  id,
}: {
  children: ReactNode;
  className?: string;
  delay?: number;
  id?: string;
}) {
  return (
    <div
      id={id}
      data-reveal=""
      className={cn("reveal", className)}
      style={{ "--reveal-delay": `${Math.round(delay * 1000)}ms` } as CSSProperties}
    >
      {children}
    </div>
  );
}
