"use client";

import * as React from "react";
import { useReducedMotion } from "framer-motion";
import { cn } from "@/lib/utils";

const machines = [
  { id: "a", label: "alpha", x: 84, y: 84 },
  { id: "b", label: "beta", x: 316, y: 84 },
  { id: "c", label: "gamma", x: 200, y: 224 },
];

const links = [
  ["a", "b"],
  ["a", "c"],
  ["b", "c"],
] as const;

function pos(id: string) {
  return machines.find((m) => m.id === id) ?? machines[0];
}

/**
 * Three machines, each linked to the other two, with a message crossing from alpha to
 * beta. The animation stops for reduced motion, and the SVG carries a full text label.
 */
export function MeshDiagram({ className }: { className?: string }) {
  const reduce = useReducedMotion();

  return (
    <figure
      className={cn(
        "relative overflow-hidden rounded-2xl border border-border bg-card/60",
        className,
      )}
      aria-label="Mesh topology"
    >
      <div aria-hidden="true" className="grid-lines absolute inset-0 opacity-30" />
      <div
        aria-hidden="true"
        className="glow-brand pointer-events-none absolute inset-0 opacity-70"
      />
      <svg
        viewBox="0 0 400 300"
        role="img"
        aria-label="Three machines, alpha, beta and gamma, each linked to the other two. A message travels from alpha's session socket to a session running on beta."
        className="relative block h-auto w-full"
      >
        <defs>
          <radialGradient id="mesh-node" cx="50%" cy="40%" r="70%">
            <stop offset="0%" stopColor="#18202b" />
            <stop offset="100%" stopColor="#0c1118" />
          </radialGradient>
        </defs>

        {links.map(([from, to]) => {
          const a = pos(from);
          const b = pos(to);
          return (
            <line
              key={`${from}${to}`}
              x1={a.x}
              y1={a.y}
              x2={b.x}
              y2={b.y}
              stroke="#2b3644"
              strokeWidth="1.25"
              strokeDasharray="3 4"
            />
          );
        })}

        {machines.map((m) => (
          <g key={m.id}>
            <circle cx={m.x} cy={m.y} r="34" fill="url(#mesh-node)" stroke="#303b4b" />
            <circle
              cx={m.x}
              cy={m.y}
              r="34"
              fill="none"
              stroke="#f26a15"
              strokeOpacity={m.id === "b" ? 0.55 : 0.16}
              strokeWidth="1.25"
            />
            <text
              x={m.x}
              y={m.y + 4}
              textAnchor="middle"
              fill="#e8edf4"
              fontFamily="var(--font-mono)"
              fontSize="12"
            >
              {m.label}
            </text>
            <circle
              cx={m.x + 24}
              cy={m.y - 24}
              r="3.2"
              fill="#3dd68c"
              aria-hidden="true"
            />
          </g>
        ))}

        {!reduce ? (
          <circle r="3.5" fill="#ff8a3d" aria-hidden="true">
            <animateMotion
              dur="2.1s"
              repeatCount="indefinite"
              path={`M ${pos("a").x} ${pos("a").y} L ${pos("b").x} ${pos("b").y}`}
            />
          </circle>
        ) : null}

        <g transform="translate(96 150)">
          <rect width="208" height="46" rx="8" fill="#0a0f15" stroke="#2b3644" />
          <text
            x="12"
            y="19"
            fill="#9aa5b4"
            fontFamily="var(--font-mono)"
            fontSize="9"
            letterSpacing="0.05em"
          >
            SendMessage
          </text>
          <text x="12" y="34" fill="#f26a15" fontFamily="var(--font-mono)" fontSize="9">
            uds:…/peers/beta-6a6dc353.sock
          </text>
        </g>
      </svg>
      <figcaption className="relative flex flex-wrap items-center justify-between gap-2 border-t border-border px-4 py-3 font-mono text-[11px] text-muted-foreground">
        <span>3 machines · every pair linked · one socket per session</span>
        <span className="inline-flex items-center gap-1.5 text-signal-up">
          <span aria-hidden="true" className="size-1.5 rounded-full bg-signal-up" />
          all up
        </span>
      </figcaption>
    </figure>
  );
}
