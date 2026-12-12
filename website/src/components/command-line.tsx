import { CopyButton } from "@/components/ui/copy-button";
import { cn } from "@/lib/utils";

/**
 * One command, in a terminal-like block, with a copy button. Long commands wrap rather
 * than scroll sideways, so the whole line is readable on a phone.
 */
export function CommandLine({
  code,
  label,
  className,
}: {
  code: string;
  label: string;
  className?: string;
}) {
  return (
    <div
      className={cn(
        "group flex w-full min-w-0 max-w-full items-start gap-3 rounded-lg border border-border bg-[#070a0e] p-3 sm:items-center sm:p-2.5 sm:pl-4",
        className,
      )}
    >
      <pre className="min-w-0 flex-1 whitespace-pre-wrap break-words font-mono text-[12px] leading-relaxed text-foreground/90 sm:text-[12.5px]">
        <code>{code}</code>
      </pre>
      <span className="shrink-0 sm:pt-0.5">
        <CopyButton value={code} label="Copy" description={`Copy: ${label}`} />
      </span>
    </div>
  );
}
