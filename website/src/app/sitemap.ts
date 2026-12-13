import type { MetadataRoute } from "next";
import { absoluteUrl } from "@/lib/site";

/**
 * One page, one URL. Section anchors are deliberately not listed: a fragment is not a
 * separate resource, and Search Console reports fragment entries as duplicates.
 */
export default function sitemap(): MetadataRoute.Sitemap {
  return [
    {
      url: absoluteUrl("/"),
      lastModified: new Date("2026-12-13T00:00:00Z"),
      changeFrequency: "weekly",
      priority: 1,
    },
  ];
}
