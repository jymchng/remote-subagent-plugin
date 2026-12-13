import type { Metadata } from "next";
import "./globals.css";
import { SiteFooter } from "@/components/site-footer";
import { NavigationHeader } from "@/components/blocks/navigation-header";
import { SITE, absoluteUrl } from "@/lib/site";
import { StructuredData } from "@/components/structured-data";

export const metadata: Metadata = {
  metadataBase: new URL(SITE.url),
  title: {
    default: `${SITE.name} — ${SITE.fullName}`,
    template: `%s · ${SITE.name}`,
  },
  description: SITE.description,
  applicationName: SITE.name,
  keywords: [
    "RSAP",
    "remote subagent",
    "Claude Code",
    "RemoteClaudeSession",
    "LocalClaudeSession",
    "SendMessage",
    "Claude Code plugin",
    "agent mesh",
    "multi-machine agents",
    "mTLS",
    "Go",
  ],
  authors: [SITE.author],
  creator: SITE.author.name,
  publisher: SITE.author.name,
  category: "developer tools",
  alternates: {
    canonical: absoluteUrl("/"),
  },
  openGraph: {
    type: "website",
    siteName: SITE.name,
    locale: SITE.locale,
    url: absoluteUrl("/"),
    title: `${SITE.name} — ${SITE.fullName}`,
    description: SITE.ogDescription,
  },
  twitter: {
    card: "summary_large_image",
    title: `${SITE.name} — ${SITE.fullName}`,
    description: SITE.tagline,
  },
  icons: {
    icon: [
      { url: "/brand/rsap-logo.png", type: "image/png", sizes: "720x720" },
      { url: "/favicon.ico", sizes: "any" },
    ],
    apple: [{ url: "/brand/apple-touch-icon.png", sizes: "180x180" }],
  },
  manifest: "/manifest.webmanifest",
  robots: {
    index: true,
    follow: true,
    googleBot: {
      index: true,
      follow: true,
      "max-image-preview": "large",
      "max-snippet": -1,
      "max-video-preview": -1,
    },
  },
  formatDetection: { telephone: false, email: false, address: false },
};

export const viewport = {
  themeColor: "#080b10",
  colorScheme: "dark" as const,
  width: "device-width",
  initialScale: 1,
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
            { label: "Questions", href: "#questions" },
          ]}
          action={{ label: "Install", href: "#install" }}
        />
        <main id="main" className="flex-1">
          {children}
        </main>
        <SiteFooter />
        <StructuredData />
      </body>
    </html>
  );
}
