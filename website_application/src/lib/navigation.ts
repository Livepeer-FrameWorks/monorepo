export interface NavigationItem {
  name: string;
  href?: string;
  icon: string;
  active?: boolean | string;
  description?: string;
  badge?: string;
  external?: boolean;
  children?: Record<string, NavigationItem>;
  /** Live count rendered as the item's badge instead of the static `badge`. */
  countBadge?: "firingIncidents";
  /**
   * Hide the item unless the signed-in user is a platform operator
   * (the platform_operator grant). Cosmetic only — the
   * GraphQL resolvers enforce the actual gate.
   */
  requiresPlatformOperator?: boolean;
}

/** Client-side mirror of the backend platform-operator gate (cosmetic only;
 * the gateway enforces the real grant from the signed token). The server's
 * capabilities reading answers when it has arrived; until then the signed
 * token's own claim does, which is the same grant the gateway checks. */
export function isPlatformOperatorUser(
  user?: { platform_operator?: boolean } | null,
  platformOperator?: boolean | null
): boolean {
  return (platformOperator ?? user?.platform_operator ?? false) === true;
}

export interface RouteInfo {
  path: string;
  name: string;
  parent: string;
  description?: string;
}

export interface Breadcrumb {
  name: string;
  href?: string;
}

const dynamicRoutes: Array<{
  pattern: RegExp;
  route: Omit<RouteInfo, "path">;
  breadcrumb: Breadcrumb[];
}> = [
  {
    pattern: /^\/streams\/[^/]+\/placement$/,
    route: { name: "Stream Placement", parent: "Content" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Content" },
      { name: "Streams", href: "/streams" },
      { name: "Stream Placement" },
    ],
  },
  {
    pattern: /^\/admin\/tenants\/[^/]+$/,
    route: { name: "Tenant Detail", parent: "Platform Admin" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Platform Admin" },
      { name: "Tenants", href: "/admin" },
      { name: "Tenant Detail" },
    ],
  },
  {
    pattern: /^\/admin\/incidents\/[^/]+$/,
    route: { name: "Incident", parent: "Platform Admin" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Platform Admin" },
      { name: "Incidents", href: "/admin/incidents" },
      { name: "Incident" },
    ],
  },
  {
    pattern: /^\/infrastructure\/incidents\/[^/]+$/,
    route: { name: "Incident", parent: "Infrastructure" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Infrastructure" },
      { name: "Incidents", href: "/infrastructure/incidents" },
      { name: "Incident" },
    ],
  },
  {
    pattern: /^\/developer\/webhooks\/[^/]+$/,
    route: { name: "Webhook Endpoint", parent: "Developer" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Developer" },
      { name: "Webhooks", href: "/developer/webhooks" },
      { name: "Webhook Endpoint" },
    ],
  },
  {
    pattern: /^\/streams\/[^/]+$/,
    route: { name: "Stream Details", parent: "Content" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Content" },
      { name: "Streams", href: "/streams" },
      { name: "Stream Details" },
    ],
  },
  {
    pattern: /^\/streams\/[^/]+\/analytics$/,
    route: { name: "Stream Analytics", parent: "Content" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Content" },
      { name: "Streams", href: "/streams" },
      { name: "Stream Analytics" },
    ],
  },
  {
    pattern: /^\/streams\/[^/]+\/health$/,
    route: { name: "Stream Health", parent: "Content" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Content" },
      { name: "Streams", href: "/streams" },
      { name: "Stream Health" },
    ],
  },
  {
    pattern: /^\/library\/[^/]+$/,
    route: { name: "Asset", parent: "Content" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Content" },
      { name: "Library", href: "/library" },
      { name: "Asset" },
    ],
  },
  {
    pattern: /^\/library\/[^/]+\/analytics$/,
    route: { name: "Asset Analytics", parent: "Content" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Content" },
      { name: "Library", href: "/library" },
      { name: "Asset Analytics" },
    ],
  },
  {
    pattern: /^\/messages\/[^/]+$/,
    route: { name: "Conversation", parent: "Support" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Support" },
      { name: "Messages", href: "/messages" },
      { name: "Conversation" },
    ],
  },
  {
    pattern: /^\/nodes\/[^/]+$/,
    route: { name: "Node Details", parent: "Infrastructure" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Infrastructure" },
      { name: "Nodes", href: "/nodes" },
      { name: "Node Details" },
    ],
  },
  {
    pattern: /^\/infrastructure\/[^/]+$/,
    route: { name: "Cluster Details", parent: "Infrastructure" },
    breadcrumb: [
      { name: "Dashboard", href: "/" },
      { name: "Infrastructure" },
      { name: "Overview", href: "/infrastructure" },
      { name: "Cluster Details" },
    ],
  },
];

function normalizePath(path: string): string {
  const [withoutQuery] = path.split(/[?#]/, 1);
  if (!withoutQuery) {
    return "/";
  }
  if (withoutQuery !== "/" && withoutQuery.endsWith("/")) {
    return withoutQuery.slice(0, -1);
  }
  return withoutQuery;
}

function findDynamicRoute(path: string) {
  return dynamicRoutes.find((route) => route.pattern.test(path));
}

// Navigation configuration for FrameWorks webapp

export const navigationConfig: Record<string, NavigationItem> = {
  // Main Dashboard - Always visible when authenticated
  dashboard: {
    name: "Dashboard",
    href: "/",
    icon: "LayoutDashboard",
    active: true,
    description: "Quick overview with KPIs and contextual hints",
  },
  globalNetwork: {
    name: "Network explorer",
    href: "/network",
    icon: "Globe",
    active: true,
    description: "FrameWorks topology and Livepeer transcoding coverage",
  },

  // Content - Streaming & Media
  content: {
    name: "Content",
    icon: "Video",
    children: {
      streams: {
        name: "Streams",
        href: "/streams",
        icon: "Radio",
        active: true,
        description: "Manage your live streams",
      },
      library: {
        name: "Library",
        href: "/library",
        icon: "FolderOpen",
        active: true,
        description: "Clips, recordings, and VOD assets in one place",
      },
    },
  },

  streamcrafter: {
    name: "StreamCrafter",
    icon: "Clapperboard",
    children: {
      goLive: {
        name: "Go Live",
        href: "/go-live",
        icon: "Signal",
        active: true,
        description: "Broadcast from your browser with scenes, overlays and media",
      },
      cloudProduction: {
        name: "Cloud production",
        href: "/streamcrafter/cloud",
        icon: "Cloud",
        active: "soon",
        description: "Mix, switch and back up live inputs on our servers",
      },
    },
  },

  // Analytics & Insights
  analytics: {
    name: "Analytics",
    icon: "BarChart3",
    children: {
      overview: {
        name: "Overview",
        href: "/analytics",
        icon: "ChartLine",
        active: true,
        description: "Real-time metrics and streaming analytics overview",
      },
      audience: {
        name: "Audience",
        href: "/analytics/audience",
        icon: "Globe2",
        active: true,
        description: "Geographic distribution, viewer sessions, and routing",
      },
      playerExperience: {
        name: "Player Experience",
        href: "/analytics/player-experience",
        icon: "Rocket",
        active: true,
        description: "Startup and playback quality (rebuffering, bitrate)",
      },
      usage: {
        name: "Usage & Costs",
        href: "/analytics/usage",
        icon: "Gauge",
        active: true,
        description: "Usage, storage, transcoding, and cost breakdown",
      },
    },
  },

  // Infrastructure Management
  infrastructure: {
    name: "Infrastructure",
    icon: "Building2",
    children: {
      overview: {
        name: "Overview",
        href: "/infrastructure",
        icon: "Server",
        active: true,
        description: "Monitor clusters, nodes, and system health in real-time",
      },
      nodes: {
        name: "Nodes",
        href: "/nodes",
        icon: "HardDrive",
        active: true,
        description: "Manage your Edge nodes and capacity",
      },
      clusters: {
        name: "Clusters",
        href: "/infrastructure/clusters",
        icon: "Server",
        active: true,
        description: "Manage cluster connections and browse the marketplace",
      },
      incidents: {
        name: "Incidents",
        href: "/infrastructure/incidents",
        icon: "AlertTriangle",
        active: true,
        countBadge: "firingIncidents",
        description: "Alerts from platform monitoring on clusters you own",
      },
      devices: {
        name: "Devices",
        href: "/devices",
        icon: "Camera",
        active: "soon",
        description: "Manage your fleet of remote AV devices",
      },
    },
  },

  // AI & Automation
  ai: {
    name: "AI & Automation",
    icon: "Bot",
    children: {
      processing: {
        name: "Computer Vision",
        href: "/ai/vision",
        icon: "Brain",
        active: "soon",
        description: "Real-time AI analysis and processing",
      },
      transcription: {
        name: "Live Transcription",
        href: "/ai/transcription",
        icon: "FileText",
        active: "soon",
        description: "Automatic speech-to-text for streams",
      },
      daydream: {
        name: "Daydream",
        href: "/ai/daydream",
        icon: "Sparkles",
        active: "soon",
        description: "Live video-to-video generative effects for streams",
      },
    },
  },

  // Account & Settings
  account: {
    name: "Account",
    icon: "User",
    children: {
      settings: {
        name: "Settings",
        href: "/settings",
        icon: "Settings",
        active: true,
        description: "Manage profile and notifications",
      },
      security: {
        name: "Security",
        href: "/account/security",
        icon: "ShieldCheck",
        active: true,
        description: "Manage your sign-ins, password and linked wallets",
      },
      verification: {
        name: "Verification",
        href: "/account/verify",
        icon: "ShieldCheck",
        active: true,
        description:
          "Verify your account for public playback, restreaming, video imports from a URL and the full free tier",
      },
      billing: {
        name: "Billing & Plans",
        href: "/account/billing",
        icon: "CreditCard",
        active: true,
        description: "Manage billing, subscriptions, and payment methods",
      },
      storage: {
        name: "Storage",
        href: "/account/storage",
        icon: "HardDrive",
        active: true,
        description: "Browse assets with cost projection and adjust retention",
      },
      placement: {
        name: "Media Placement",
        href: "/account/placement",
        icon: "Globe",
        active: true,
        description: "Choose ingest and viewer capacity, fallback, and restrictions",
      },
    },
  },

  // Team & Collaboration
  team: {
    name: "Team",
    icon: "Users",
    children: {
      members: {
        name: "Team Members",
        href: "/team",
        icon: "UserPlus",
        active: "soon",
        description: "Invite and manage team members",
      },
      permissions: {
        name: "Permissions",
        href: "/team/permissions",
        icon: "Shield",
        active: "soon",
        description: "Configure role-based access control",
      },
      activity: {
        name: "Team Activity",
        href: "/team/activity",
        icon: "ScrollText",
        active: "soon",
        description: "View team member activity and logs",
      },
    },
  },

  // Developer Tools
  developer: {
    name: "Developer",
    icon: "Code2",
    children: {
      credentials: {
        name: "Credentials",
        href: "/developer/api-keys",
        icon: "Key",
        active: true,
        description: "Manage API tokens and playback signing keys",
      },
      playground: {
        name: "Playground",
        href: "/developer/playground",
        icon: "Code2",
        active: true,
        description: "Interactive GraphQL explorer with schema docs",
      },
      features: {
        name: "Features",
        href: "/developer/features",
        icon: "LayoutGrid",
        active: true,
        description:
          "Browse every platform feature with API / MCP / webapp / docs coverage and try queries in the playground",
      },
      webhooks: {
        name: "Webhooks",
        href: "/developer/webhooks",
        icon: "Webhook",
        active: true,
        description: "Signed event deliveries to your endpoints, with a delivery log and replay",
      },
      sdks: {
        name: "SDKs & Libraries",
        href: "/developer/sdks",
        icon: "Package",
        active: true,
        description: "Player and Studio SDKs for React, Svelte, and vanilla JS",
      },
    },
  },

  // Support & Community
  support: {
    name: "Support",
    icon: "MessageCircle",
    children: {
      skipper: {
        name: "Skipper",
        href: "/skipper",
        icon: "Bot",
        active: true,
        description: "AI video consultant for diagnostics, analytics, and stream help",
      },
      messages: {
        name: "Messages",
        href: "/messages",
        icon: "MessageSquare",
        active: true,
        description: "Contact support and view conversation history",
      },
    },
  },

  // Platform administration (platform_operator grant only; resolver-gated)
  admin: {
    name: "Platform Admin",
    icon: "ShieldCheck",
    requiresPlatformOperator: true,
    children: {
      tenants: {
        name: "Tenants",
        href: "/admin",
        icon: "Building2",
        active: true,
        requiresPlatformOperator: true,
        description: "Cross-tenant activity, billing, and content",
      },
      clusters: {
        name: "Clusters",
        href: "/admin/clusters",
        icon: "Server",
        active: true,
        requiresPlatformOperator: true,
        description: "Cluster pivot: live stats and resident tenants",
      },
      incidents: {
        name: "Incidents",
        href: "/admin/incidents",
        icon: "AlertTriangle",
        active: true,
        requiresPlatformOperator: true,
        description: "Platform and tenant incidents across all clusters",
      },
    },
  },
};

const hiddenRoutes: RouteInfo[] = [
  {
    path: "/developer",
    name: "Credentials",
    parent: "Developer",
    description: "Manage API tokens and playback signing keys",
  },
  {
    path: "/developer/signing-keys",
    name: "Signing Keys",
    parent: "Developer",
    description: "Customer-managed ES256 keys for minting viewer playback JWTs",
  },
  {
    path: "/infrastructure/marketplace",
    name: "Marketplace",
    parent: "Infrastructure",
    description: "Discover and connect to available clusters",
  },
  {
    path: "/view",
    name: "Viewer",
    parent: "Content",
    description: "Viewer playback route",
  },
];

function getNavigationRoutes(): RouteInfo[] {
  const routes: RouteInfo[] = [
    {
      path: "/",
      name: "Dashboard",
      parent: "root",
    },
  ];

  for (const [sectionKey, section] of Object.entries(navigationConfig)) {
    if (sectionKey !== "dashboard" && section.href) {
      const route: RouteInfo = {
        path: section.href,
        name: section.name,
        parent: "root",
      };
      if (section.description) {
        route.description = section.description;
      }
      routes.push(route);
    }

    if (!section.children) continue;
    for (const child of Object.values(section.children)) {
      if (!child.href) continue;
      const route: RouteInfo = {
        path: child.href,
        name: child.name,
        parent: section.name,
      };
      if (child.description) {
        route.description = child.description;
      }
      routes.push(route);
    }
  }

  return routes;
}

const routesByPath = new Map<string, RouteInfo>(
  [...getNavigationRoutes(), ...hiddenRoutes].map((route) => [route.path, route])
);

export function getRouteInfo(path: string): RouteInfo | null {
  const normalizedPath = normalizePath(path);
  const staticRoute = routesByPath.get(normalizedPath);
  if (staticRoute) {
    return staticRoute;
  }

  const match = findDynamicRoute(normalizedPath);
  if (match) {
    return { path: normalizedPath, ...match.route };
  }

  return null;
}

export function getAllRoutes(): RouteInfo[] {
  return [...routesByPath.values()];
}

export function getBreadcrumbs(path: string): Breadcrumb[] {
  const normalizedPath = normalizePath(path);

  if (normalizedPath === "/") {
    return [{ name: "Dashboard" }];
  }

  const staticRoute = routesByPath.get(normalizedPath);
  if (staticRoute) {
    if (staticRoute.parent === "root") {
      return [{ name: "Dashboard", href: "/" }, { name: staticRoute.name }];
    }
    return [
      { name: "Dashboard", href: "/" },
      { name: staticRoute.parent },
      { name: staticRoute.name },
    ];
  }

  const dynamicRoute = findDynamicRoute(normalizedPath);
  if (dynamicRoute) {
    return dynamicRoute.breadcrumb;
  }

  return [{ name: "Dashboard", href: "/" }];
}
