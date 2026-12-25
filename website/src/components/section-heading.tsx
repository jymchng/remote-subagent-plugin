import type { ReactNode } from "react";
import { cn } from "@/lib/utils";

export function SectionHeading({
  title,
  description,
  id,
  className,
}: {
  title: string;
  description?: ReactNode;
  id?: string;
  className?: string;
}) {
  return (
    <div className={cn("max-w-3xl", className)}>
      <h2
        id={id}
        className="text-[1.7rem] font-semibold leading-tight tracking-[-0.02em] text-balance text-foreground sm:text-4xl"
      >
        {title}
      </h2>
      {description ? (
        <p className="mt-4 max-w-2xl text-base leading-relaxed text-pretty text-muted-foreground">{description}</p>
      ) : null}
    </div>
  );
}
