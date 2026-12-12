"use client";

import * as React from "react";
import { AnimatePresence, motion, useReducedMotion } from "framer-motion";
import { Check, Copy, X } from "lucide-react";
import { cn } from "@/lib/utils";

type CopyState = "idle" | "copied" | "error";

export interface CopyButtonProps
  extends Omit<React.ButtonHTMLAttributes<HTMLButtonElement>, "value" | "onCopy"> {
  value: string;
  label?: string;
  /** Accessible name; defaults to "<label> to clipboard". Pass something specific when several buttons share a page. */
  description?: string;
  resetMs?: number;
  onCopy?: (value: string) => void;
}

/**
 * CPNUI copy-button, restyled for this site's dark tokens. The icon morphs from copy to
 * check, an error state appears when the browser blocks the clipboard, and a polite live
 * region announces the result.
 */
export function CopyButton({
  value,
  label = "Copy",
  description,
  resetMs = 1800,
  onCopy,
  className,
  ...props
}: CopyButtonProps) {
  const [state, setState] = React.useState<CopyState>("idle");
  const timer = React.useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const reduce = useReducedMotion();
  React.useEffect(() => () => clearTimeout(timer.current), []);

  const copy = async () => {
    clearTimeout(timer.current);
    try {
      await navigator.clipboard.writeText(value);
      setState("copied");
      onCopy?.(value);
    } catch {
      setState("error");
    }
    timer.current = setTimeout(() => setState("idle"), resetMs);
  };

  const Icon = state === "copied" ? Check : state === "error" ? X : Copy;
  const text = state === "copied" ? "Copied" : state === "error" ? "Blocked" : label;

  return (
    <>
      <button
        type="button"
        onClick={copy}
        aria-label={description ?? `${label} to clipboard`}
        className={cn(
          "inline-flex h-8 cursor-pointer items-center justify-center gap-1.5 rounded-md border border-border bg-secondary/60 px-2.5 font-mono text-xs text-muted-foreground transition-colors duration-200 hover:border-border hover:bg-secondary hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background",
          state === "copied" && "border-signal-up/40 text-signal-up",
          state === "error" && "border-destructive/40 text-destructive",
          className,
        )}
        {...props}
      >
        <span className="relative grid size-3.5 place-items-center">
          <AnimatePresence mode="popLayout" initial={false}>
            <motion.span
              key={state}
              initial={reduce ? false : { scale: 0.4, opacity: 0, rotate: -45 }}
              animate={{ scale: 1, opacity: 1, rotate: 0 }}
              exit={reduce ? { opacity: 0 } : { scale: 0.4, opacity: 0, rotate: 45 }}
              transition={{ duration: 0.16 }}
              className="absolute"
            >
              <Icon className="size-3.5" aria-hidden="true" />
            </motion.span>
          </AnimatePresence>
        </span>
        <span aria-hidden="true">{text}</span>
      </button>      <span role="status" className="sr-only">
        {state === "copied"
          ? "Copied to clipboard"
          : state === "error"
            ? "Copy failed: the browser blocked clipboard access"
            : ""}
      </span>
    </>
  );
}
