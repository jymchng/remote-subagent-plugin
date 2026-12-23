import type { Metadata } from "next";
import { Hero } from "@/components/sections/hero";
import { HowItWorks } from "@/components/sections/how-it-works";
import { Commands } from "@/components/sections/commands";
import { Evidence } from "@/components/sections/evidence";
import { Recordings } from "@/components/sections/recordings";
import { Install } from "@/components/sections/install";
import { Design } from "@/components/sections/design";
import { Limits } from "@/components/sections/limits";
import { KeepReading } from "@/components/sections/keep-reading";
import { FinalCta } from "@/components/sections/final-cta";
import { absoluteUrl } from "@/lib/site";
export const metadata: Metadata = {
  // The page only adds its canonical URL. Everything else comes from the layout: a page-level
  // `openGraph` object would replace the layout's whole openGraph block (Next merges metadata
  // shallowly), dropping `siteName` and `locale`.
  alternates: { canonical: absoluteUrl("/") },
};

export default function Home() {
  return (
    <>
      <Hero />
      <HowItWorks />
      <Commands />
      <Recordings />
        <Evidence />
      <Install />
      <Design />
      <Limits />
      <KeepReading />
      <FinalCta />
    </>
  );
}
