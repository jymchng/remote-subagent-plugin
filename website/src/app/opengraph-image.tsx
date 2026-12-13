import { ImageResponse } from "next/og";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { SITE } from "@/lib/site";

/**
 * The social card. Rendered once at build time and served from `/opengraph-image`; both
 * the Open Graph and the Twitter tags point at it.
 */

export const alt = `${SITE.name} — ${SITE.fullName}. ${SITE.tagline}`;
export const size = { width: 1200, height: 630 };
export const contentType = "image/png";

// Read once at module scope: these files are part of the build, not request data.
const fontsDir = join(process.cwd(), "src/app/og-assets/fonts");
const [sansRegular, sansSemiBold, monoRegular] = await Promise.all([
  readFile(join(fontsDir, "IBMPlexSans-Regular.ttf")),
  readFile(join(fontsDir, "IBMPlexSans-SemiBold.ttf")),
  readFile(join(fontsDir, "JetBrainsMono-Regular.ttf")),
]);

const machines = [
  { label: "alpha", x: 0, y: 0 },
  { label: "beta", x: 210, y: 0 },
  { label: "gamma", x: 105, y: 132 },
];

export default function OpengraphImage() {
  return new ImageResponse(
    (
      <div
        style={{
          width: "100%",
          height: "100%",
          display: "flex",
          background: "#080b10",
          color: "#e6eaf0",
          fontFamily: "IBM Plex Sans",
          position: "relative",
        }}
      >
        {/* warm glow, the same one the hero uses */}
        <div
          style={{
            position: "absolute",
            inset: 0,
            background:
              "radial-gradient(720px 420px at 82% 12%, rgba(242,106,21,0.20), transparent 70%)",
            display: "flex",
          }}
        />
        <div
          style={{
            position: "absolute",
            inset: 0,
            backgroundImage:
              "linear-gradient(to right, rgba(32,40,52,0.55) 1px, transparent 1px), linear-gradient(to bottom, rgba(32,40,52,0.55) 1px, transparent 1px)",
            backgroundSize: "56px 56px",
            display: "flex",
          }}
        />

        <div
          style={{
            position: "relative",
            display: "flex",
            flexDirection: "column",
            justifyContent: "space-between",
            padding: "64px 72px",
            width: "100%",
            height: "100%",
          }}
        >
          <div style={{ display: "flex", alignItems: "center", gap: 16 }}>
            <div
              style={{
                display: "flex",
                alignItems: "center",
                justifyContent: "center",
                width: 44,
                height: 44,
                borderRadius: 10,
                background: "#f26a15",
                color: "#120a04",
                fontFamily: "JetBrains Mono",
                fontSize: 24,
                fontWeight: 700,
              }}
            >
              &gt;_
            </div>
            <div style={{ display: "flex", flexDirection: "column" }}>
              <div style={{ fontFamily: "JetBrains Mono", fontSize: 24, color: "#f0f4f9" }}>
                rsap
              </div>
              <div style={{ fontSize: 17, color: "#9aa5b4" }}>{SITE.fullName}</div>
            </div>
          </div>

          <div style={{ display: "flex", flexDirection: "column", gap: 18, maxWidth: 760 }}>
            <div
              style={{
                fontSize: 64,
                fontWeight: 600,
                lineHeight: 1.08,
                letterSpacing: "-0.03em",
                color: "#f0f4f9",
                display: "flex",
                flexWrap: "wrap",
              }}
            >
              <span>Claude Code sessions on</span>
              <span style={{ color: "#f26a15", marginLeft: 14 }}>every machine</span>
              <span style={{ marginLeft: 14 }}>you own.</span>
            </div>
            <div style={{ fontSize: 26, lineHeight: 1.4, color: "#9aa5b4", maxWidth: 680 }}>
              RemoteClaudeSession on any machine, SendMessage between any sessions. One static Go
              binary per host, mutual TLS, no orchestrator.
            </div>
          </div>

          <div style={{ display: "flex", alignItems: "flex-end", justifyContent: "space-between" }}>
            <div style={{ display: "flex", alignItems: "center", gap: 28 }}>
              {[
                ["1", "static binary"],
                ["2", "TCP ports"],
                ["0", "runtimes to install"],
              ].map(([value, label]) => (
                <div key={label} style={{ display: "flex", alignItems: "baseline", gap: 8 }}>
                  <div
                    style={{
                      fontFamily: "JetBrains Mono",
                      fontSize: 28,
                      color: "#e6eaf0",
                    }}
                  >
                    {value}
                  </div>
                  <div style={{ fontSize: 17, color: "#9aa5b4" }}>{label}</div>
                </div>
              ))}
            </div>
            <div
              style={{
                display: "flex",
                fontFamily: "JetBrains Mono",
                fontSize: 18,
                color: "#f26a15",
              }}
            >
              {SITE.url.replace("https://", "")}
            </div>
          </div>
        </div>

        {/* the mesh, drawn in the corner */}
        <div
          style={{
            position: "absolute",
            right: 64,
            top: 120,
            width: 330,
            height: 240,
            display: "flex",
          }}
        >
          <svg width="330" height="240" viewBox="0 0 330 240">
            <line x1="105" y1="34" x2="231" y2="34" stroke="#2b3644" strokeWidth="1.5" strokeDasharray="4 5" />
            <line x1="105" y1="34" x2="168" y2="176" stroke="#2b3644" strokeWidth="1.5" strokeDasharray="4 5" />
            <line x1="231" y1="34" x2="168" y2="176" stroke="#2b3644" strokeWidth="1.5" strokeDasharray="4 5" />
            {machines.map((m) => (
              <g key={m.label}>
                <circle cx={m.x + 30} cy={m.y + 30} r="30" fill="#0c1118" stroke="#303b4b" />
                <circle
                  cx={m.x + 30}
                  cy={m.y + 30}
                  r="30"
                  fill="none"
                  stroke="#f26a15"
                  strokeOpacity={m.label === "beta" ? 0.6 : 0.18}
                />
                <circle cx={m.x + 52} cy={m.y + 10} r="3.5" fill="#3dd68c" />
              </g>
            ))}
            <circle cx="140" cy="34" r="4" fill="#ff8a3d" />
          </svg>
        </div>
      </div>
    ),
    {
      ...size,
      fonts: [
        { name: "IBM Plex Sans", data: sansRegular, weight: 400, style: "normal" },
        { name: "IBM Plex Sans", data: sansSemiBold, weight: 600, style: "normal" },
        { name: "JetBrains Mono", data: monoRegular, weight: 400, style: "normal" },
        { name: "JetBrains Mono", data: monoRegular, weight: 700, style: "normal" },
      ],
    },
  );
}
