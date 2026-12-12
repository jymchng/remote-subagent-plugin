import type { Metadata } from "next";
import "./globals.css";
import { SiteFooter } from "@/components/site-footer";
import { NavigationHeader } from "@/components/blocks/navigation-header";

export const metadata: Metadata = {
  metadataBase: new URL("https://rsap.dev"),
  title: {
    default: "RSAP — Remote Subagent Proxy for Claude Code",
    template: "%s · RSAP",
  },
  description:
    "Machines running Claude Code form a mesh. Start a LocalClaudeSession or RemoteClaudeSession on any machine and SendMessage any session, with one static Go binary per machine.",
  applicationName: "RSAP",
  keywords: [
    "Claude Code",
    "remote subagent",
    "agent mesh",
    "SendMessage",
    "mTLS",
    "Go",
    "plugin",
  ],
  authors: [{ name: "jymchng", url: "https://github.com/jymchng" }],
  openGraph: {
    type: "website",
    siteName: "RSAP",
    title: "RSAP — Remote Subagent Proxy for Claude Code",
    description:
      "Claude Code sessions on any machine of a mesh, addressed with uds: and messaged with SendMessage.",
  },
  twitter: {
    card: "summary_large_image",
    title: "RSAP — Remote Subagent Proxy for Claude Code",
    description:
      "Start and talk to Claude Code sessions on any machine of a mesh. One static Go binary.",
  },
  icons: {
    icon: "/brand/rsap-logo.png",
  },
  robots: { index: true, follow: true },
};

export default function RootLayout({
  children,
}: Readonly<{ children: React.ReactNode }>) {
  return (
    <html lang="en" className="h-full">
      <body className="flex min-h-full flex-col">
        <a
          href="#main"
          className="sr-only focus:not-sr-only focus:fixed focus:top-3 focus:left-3 focus:z-[60] focus:rounded-md focus:bg-primary focus:px-3 focus:py-2 focus:text-sm focus:font-medium focus:text-primary-foreground"
        >
          Skip to content
        </a>
        <NavigationHeader
          brand="rsap"
          links={[
            { label: "How it works", href: "#how-it-works" },
            { label: "Commands", href: "#commands" },
            { label: "Evidence", href: "#evidence" },
            { label: "Limits", href: "#limits" },
          ]}
          action={{ label: "Install", href: "#install" }}
        />
        <main id="main" className="flex-1">
          {children}
        </main>
        <SiteFooter />
      </body>
    </html>
  );
}
