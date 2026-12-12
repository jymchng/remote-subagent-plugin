import type { ReactNode } from "react";
import { cn } from "@/lib/utils";

export function Eyebrow({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <span
      className={cn(
        "inline-flex items-center gap-2 font-mono text-[11px] tracking-[0.08em] text-muted-foreground uppercase",
        className,
      )}
    >
      <span aria-hidden="true" className="h-px w-5 bg-brand" />
      {children}
    </span>
  );
}

export function SectionHeading({
  eyebrow,
  title,
  description,
  id,
  className,
  action,
}: {
  eyebrow: string;
  title: string;
  description?: ReactNode;
  id?: string;
  className?: string;
  action?: ReactNode;
}) {
  return (
    <div className={cn("flex flex-col gap-5 md:flex-row md:items-end md:justify-between", className)}>
      <div className="max-w-2xl">
        <Eyebrow>{eyebrow}</Eyebrow>
        <h2
          id={id}
          className="mt-3 text-2xl font-semibold tracking-[-0.02em] text-balance text-foreground sm:text-3xl"
        >
          {title}
        </h2>
        {description ? (
          <p className="mt-3 max-w-xl text-[15px] leading-relaxed text-pretty text-muted-foreground">
            {description}
          </p>
        ) : null}
      </div>
      {action ? <div className="shrink-0">{action}</div> : null}
    </div>
  );
}
