// Shared by all three webapps. Deployment-specific values live in the
// VITE_* generated surface (see pkg/configgen); these are fixed.

export const BRAND_NAME = "FrameWorks";

export const MARKETING_SITE_URL = "https://frameworks.network";
export const APP_SITE_URL = "https://chartroom.frameworks.network";
export const DOCS_SITE_URL = "https://logbook.frameworks.network";
export const API_SITE_URL = "https://bridge.frameworks.network";
export const FORMS_SITE_URL = "https://steward.frameworks.network";
export const CONTACT_EMAIL = "info@frameworks.network";
export const ABUSE_EMAIL = "abuse@frameworks.network";

// Version of the Terms of Service and Acceptable Use Policy as published on
// the marketing site. Change it whenever either text changes. Sign-up sends it
// and Commodore stores it with the acceptance time, refusing any other value,
// so change api_control's currentTermsVersion in the same commit.
export const TERMS_VERSION = "2026-12-13";

export const GITHUB_URL = "https://github.com/livepeer-frameworks/monorepo";
export const LIVEPEER_URL = "https://livepeer.org";
export const LIVEPEER_EXPLORER_URL = "https://explorer.livepeer.org";
export const FORUM_URL = "https://forum.frameworks.network";
export const DISCORD_URL = "https://discord.gg/9J6haUjdAq";
export const DISCORD_GUILD_ID = "1396822950421991495";
export const TWITTER_URL = "https://x.com/GetFrames";

export interface MarketingRouteSeo {
  id: string;
  path: string;
  title: string;
  description: string;
}

export const MARKETING_ROUTES: MarketingRouteSeo[] = [
  {
    id: "home",
    path: "/",
    title: "FrameWorks - Independent Video Cloud, Hosted or Self-Hosted",
    description:
      "A complete live video cloud built by the team behind MistServer. Ingest, process, route, deliver, record, and analyze video on our infrastructure, your own, or both.",
  },
  {
    id: "analytics",
    path: "/analytics",
    title: "FrameWorks Analytics - Real-Time Streaming Telemetry, QoE & Geo Insights",
    description:
      "See why viewer X connected to edge Y. FrameWorks gives every plan real-time viewer geo, routing decisions, player QoE, VOD retention, and transparent usage analytics - your data, on your infrastructure.",
  },
  {
    id: "pricing",
    path: "/pricing",
    title: "FrameWorks Pricing - Hosted, Hybrid, and Self-Hosted Video Cloud",
    description:
      "Transparent pricing for a complete video cloud. Use FrameWorks hosted infrastructure, connect your own edges, or self-host the full media and control-plane stack.",
  },
  {
    id: "about",
    path: "/about",
    title: "About FrameWorks - Built by the Team Behind MistServer",
    description:
      "FrameWorks is a complete video cloud built on more than 15 years of MistServer media engineering, with hosted, hybrid, and fully self-hosted deployment.",
  },
  {
    id: "showcase",
    path: "/showcase",
    title: "FrameWorks Showcase - What Ships Today and What Comes Next",
    description:
      "What ships on FrameWorks today, what is up next, and what is further out, led by the StreamCrafter browser studio.",
  },
  {
    id: "stream-test",
    path: "/stream-test",
    title: "Stream Test - Try the FrameWorks Player and StreamCrafter",
    description:
      "Test HLS, DASH, WHEP, and MistServer playback in your browser, or publish to any WHIP endpoint with StreamCrafter.",
  },
  {
    id: "contact",
    path: "/contact",
    title: "Contact FrameWorks - Talk to the Video Engineers",
    description:
      "Talk to the video engineers who build FrameWorks and MistServer about a project, trial usage, custom pricing, or a shared Slack or WhatsApp channel.",
  },
  {
    id: "network",
    path: "/network",
    title: "FrameWorks Network Explorer - Infrastructure and Livepeer Transcoding Map",
    description:
      "A live map of FrameWorks infrastructure and the Livepeer orchestrators that transcode its streams, with regional prices and measured transcoding performance.",
  },
  {
    id: "status",
    path: "/status",
    title: "FrameWorks Status - Live Streaming Network Health",
    description:
      "View FrameWorks platform and edge cluster status for live streaming routing, ingest, playback, and infrastructure health.",
  },
  {
    id: "privacy",
    path: "/privacy",
    title: "FrameWorks Privacy Policy",
    description:
      "Read the FrameWorks privacy policy for account, billing, streaming, analytics, and operational data.",
  },
  {
    id: "terms",
    path: "/terms",
    title: "FrameWorks Terms of Service",
    description:
      "Read the FrameWorks terms for using hosted, hybrid, and self-hosted live streaming services.",
  },
  {
    id: "aup",
    path: "/aup",
    title: "FrameWorks Acceptable Use Policy",
    description:
      "Read the FrameWorks acceptable use policy for live streaming, hosted infrastructure, self-hosted clusters, and platform accounts.",
  },
  {
    id: "abuse",
    path: "/abuse",
    title: "Report Abuse & Copyright Infringement - FrameWorks",
    description:
      "Report illegal content or copyright infringement on FrameWorks. What a notice must contain, how we review it, our repeat-infringer policy, and how to appeal a decision.",
  },
  {
    id: "security",
    path: "/security",
    title: "FrameWorks Security & Responsible Disclosure",
    description:
      "Report a vulnerability to FrameWorks. Our disclosure policy covers reporting channels, scope, rules of engagement, and safe harbor for good-faith security research.",
  },
];

// Marketing landing demo fixtures. Each entry is a public playback_id whose
// upstream is declared in gitops bootstrap (commodore.pull_streams). The
// commodore bootstrap reconciler creates a row in commodore.streams with this
// exact playback_id, plus a sibling commodore.stream_pull_sources row with the
// configured source_uri. The landing-page player resolves these like any
// public stream — viewer arrives, /source picks the origin, Mist starts the pull.
//
// Adding a fixture: declare it in gitops bootstrap.yaml's commodore.pull_streams,
// then append the matching {id, label} entry here. Removing: delete from both.
export interface DemoFixture {
  id: string;
  label: string;
}

export const DEMO_FIXTURES: DemoFixture[] = [{ id: "frameworks-demo", label: "Demo" }];

// First fixture's playback_id, kept for callers that want a single string.
// Prefer DEMO_FIXTURES for any UI that wants to surface the toggle.
export const DEMO_STREAM_NAME = DEMO_FIXTURES[0].id;

// Protocol defaults — standard ports/paths baked into MistServer and edge nodes.
export const STREAMING_RTMP_PORT = "1935";
export const STREAMING_SRT_PORT = "8889";
export const STREAMING_RTMP_PATH = "/live";
export const STREAMING_HLS_PATH = "/hls";
export const STREAMING_WEBRTC_PATH = "/webrtc";
export const STREAMING_EMBED_PATH = "/";
