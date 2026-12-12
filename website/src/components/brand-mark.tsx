import Image from "next/image";
import Link from "next/link";
import { cn } from "@/lib/utils";

export function BrandMark({ className }: { className?: string }) {
  return (
    <Link
      href="#top"
      className={cn(
        "group inline-flex items-center gap-2.5 rounded-md focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background",
        className,
      )}
    >
      <span className="relative grid size-8 place-items-center overflow-hidden rounded-md bg-secondary ring-1 ring-border">
        <Image
          src="/brand/rsap-logo.webp"
          alt=""
          width={32}
          height={32}
          className="size-7 object-contain"
          priority
        />
      </span>
      <span className="flex flex-col leading-none">
        <span className="font-mono text-sm font-semibold tracking-tight text-foreground">rsap</span>
        <span className="mt-1 hidden text-[11px] text-muted-foreground sm:block">
          Remote Subagent Proxy
        </span>
      </span>
    </Link>
  );
}
