import { SITE, absoluteUrl } from "@/lib/site";
import { faq } from "@/lib/site-data";

/**
 * JSON-LD for search engines: what the project is (SoftwareApplication), the people and
 * licence behind it, and the questions the page actually answers (FAQPage). Every string
 * here is also visible on the page, which is what Google requires of FAQ markup.
 */
export function StructuredData() {
  const software = {
    "@context": "https://schema.org",
    "@type": "SoftwareApplication",
    name: SITE.name,
    alternateName: `RSAP — ${SITE.fullName}`,
    description: SITE.description,
    url: absoluteUrl("/"),
    applicationCategory: "DeveloperApplication",
    applicationSubCategory: "AI agent orchestration",
    operatingSystem: "Linux",
    softwareVersion: SITE.version,
    license: `${SITE.repo}/blob/main/LICENSE`,
    isAccessibleForFree: true,
    offers: {
      "@type": "Offer",
      price: 0,
      priceCurrency: "USD",
    },
    codeRepository: SITE.repo,
    programmingLanguage: "Go",
    author: {
      "@type": "Person",
      name: SITE.author.name,
      url: SITE.author.url,
    },
    sameAs: [SITE.repo],
  };

  const website = {
    "@context": "https://schema.org",
    "@type": "WebSite",
    name: SITE.name,
    url: absoluteUrl("/"),
    description: SITE.description,
    inLanguage: SITE.locale,
    publisher: {
      "@type": "Person",
      name: SITE.author.name,
      url: SITE.author.url,
    },
  };

  const faqPage = {
    "@context": "https://schema.org",
    "@type": "FAQPage",
    mainEntity: faq.map((item) => ({
      "@type": "Question",
      name: item.q,
      acceptedAnswer: {
        "@type": "Answer",
        text: item.a,
      },
    })),
  };

  return (
    <script
      type="application/ld+json"
      // The data is built here from constants, never from user input.
      dangerouslySetInnerHTML={{
        __html: JSON.stringify([software, website, faqPage]).replace(/</g, "\\u003c"),
      }}
    />
  );
}
