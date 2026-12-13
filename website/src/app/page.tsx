import type { Metadata } from "next";
import { Hero } from "@/components/sections/hero";
import { HowItWorks } from "@/components/sections/how-it-works";
import { Commands } from "@/components/sections/commands";
import { Evidence } from "@/components/sections/evidence";
import { Install } from "@/components/sections/install";
import { Design } from "@/components/sections/design";
import { Limits } from "@/components/sections/limits";
import { KeepReading } from "@/components/sections/keep-reading";
import { FinalCta } from "@/components/sections/final-cta";
import { SITE, absoluteUrl } from "@/lib/site";

export const metadata: Metadata = {
  // The page carries the canonical URL and its own social text; the layout supplies the
  // shared defaults (icons, manifest, robots, the image rendered from opengraph-image.tsx).
  alternates: { canonical: absoluteUrl("/") },
  openGraph: {
    type: "website",
    title: `${SITE.name} — ${SITE.fullName}`,
    description: SITE.description,
    url: absoluteUrl("/"),
  },
};

export default function Home() {
  return (
    <>
      <Hero />
      <HowItWorks />
      <Commands />
      <Evidence />
      <Install />
      <Design />
      <Limits />
      <KeepReading />
      <FinalCta />
    </>
  );
}
