import { Hero } from "@/components/sections/hero";
import { HowItWorks } from "@/components/sections/how-it-works";
import { Commands } from "@/components/sections/commands";
import { Evidence } from "@/components/sections/evidence";
import { Install } from "@/components/sections/install";
import { Design } from "@/components/sections/design";
import { Limits } from "@/components/sections/limits";
import { FinalCta } from "@/components/sections/final-cta";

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
      <FinalCta />
    </>
  );
}
