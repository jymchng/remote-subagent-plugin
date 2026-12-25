"use client";

import * as React from "react";
import { Pause, Play } from "lucide-react";
import { cn } from "@/lib/utils";

/** Written by tools/termrec.py: every distinct line once, and per frame its time and the lines on the screen. */
export type Recording = {
  cols: number;
  rows: number;
  styles: string[];
  lines: (string | number)[][];
  frames: number[][];
};

const HOLD = 5; // seconds the last screen stays before it starts again
const SPEED = 2; // the pages that show a player say so

function parseCss(css: string): React.CSSProperties {
  const out: Record<string, string> = {};
  for (const rule of css.split(";")) {
    const at = rule.indexOf(":");
    if (at > 0) {
      out[rule.slice(0, at).replace(/-(\w)/g, (_, c: string) => c.toUpperCase())] = rule.slice(at + 1);
    }
  }
  return out;
}

const Line = React.memo(function Line({
  runs,
  styles,
}: {
  runs: (string | number)[];
  styles: React.CSSProperties[];
}) {
  const spans: React.ReactNode[] = [];
  for (let i = 0; i < runs.length; i += 2) {
    spans.push(
      <span key={i} style={styles[runs[i + 1] as number]}>
        {runs[i]}
      </span>,
    );
  }
  return <div className="h-[1.35em]">{spans}</div>;
});

/**
 * Plays a recorded terminal while it is in view. The server renders the last screen, so the result can be read without
 * JavaScript, and it stays there for people who prefer reduced motion until they press play.
 */
export function TerminalPlayer({ recording, title, label, resultFirst = false }: {
  recording: Recording;
  title: string;
  label: string;
  /** Hold the finished screen before the first replay, for a player at the top of the page. */
  resultFirst?: boolean;
}) {
  const { frames, lines, rows, cols } = recording;
  const end = frames[frames.length - 1][0];
  const styles = React.useMemo(() => recording.styles.map(parseCss), [recording.styles]);
  const [index, setIndex] = React.useState(frames.length - 1);
  const [playing, setPlaying] = React.useState(false);
  const root = React.useRef<HTMLDivElement>(null);
  const bar = React.useRef<HTMLSpanElement>(null);
  const clock = React.useRef(resultFirst ? end : 0);
  const byHand = React.useRef(false); // the visitor used the button: do not start by ourselves any more

  React.useEffect(() => {
    const el = root.current;
    if (!el || window.matchMedia("(prefers-reduced-motion: reduce)").matches) return;
    const seen = new IntersectionObserver(
      ([entry]) => {
        if (!byHand.current) setPlaying(entry.isIntersecting);
      },
      { threshold: 0.35 },
    );
    seen.observe(el);
    return () => seen.disconnect();
  }, []);

  React.useEffect(() => {
    if (!playing) return;
    let raf = 0;
    let before = performance.now();
    const tick = (now: number) => {
      const passed = Math.min(now - before, 250) / 1000;
      // The last screen holds in real time, so that it can be read.
      clock.current += clock.current < end ? passed * SPEED : passed;
      before = now;
      if (clock.current > end + HOLD) clock.current = 0;
      let i = 0;
      while (i + 1 < frames.length && frames[i + 1][0] <= clock.current) i++;
      setIndex(i);
      if (bar.current) bar.current.style.transform = `scaleX(${Math.min(1, clock.current / end)})`;
      raf = requestAnimationFrame(tick);
    };
    raf = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(raf);
  }, [playing, frames, end]);

  const frame = frames[index];
  return (
    <div ref={root} className="overflow-hidden rounded-lg border border-border bg-[#0d1117]">
      <div className="flex items-center justify-between gap-3 border-b border-border px-3 py-1.5">
        <span className="truncate font-mono text-[11px] text-muted-foreground">{title}</span>
        <button
          type="button"
          onClick={() => {
            byHand.current = true;
            setPlaying(!playing);
          }}
          aria-label={`${playing ? "Pause" : "Play"} recording: ${label}`}
          className="inline-flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          {playing ? <Pause className="size-3.5" aria-hidden="true" /> : <Play className="size-3.5" aria-hidden="true" />}
        </button>
      </div>
      <div className="overflow-x-auto" tabIndex={0} role="group" aria-label={`Terminal: ${label}`}>
        <div className="@container min-w-[560px] p-3">
          <div
            role="img"
            aria-label={`Terminal recording: ${label}`}
            className={cn("overflow-hidden font-mono leading-[1.35] whitespace-pre text-[#dcdfe4]")}
            style={{
              fontSize: `calc(100cqw / ${(cols * 0.6).toFixed(1)})`,
              height: `calc(100cqw / ${(cols * 0.6).toFixed(1)} * ${(rows * 1.35).toFixed(2)})`,
              fontVariantLigatures: "none",
            }}
          >
            {frame.slice(1).map((line, row) => (
              <Line key={row} runs={lines[line]} styles={styles} />
            ))}
          </div>
        </div>
      </div>
      <span aria-hidden="true" className="block h-0.5 bg-border">
        <span ref={bar} className="block h-full origin-left bg-brand" style={{ transform: "scaleX(1)" }} />
      </span>
    </div>
  );
}
