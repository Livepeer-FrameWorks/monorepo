import { index, route } from "@react-router/dev/routes";

export default [
  index("./routes/home.jsx"),
  route("analytics", "./routes/analytics.jsx"),
  route("pricing", "./routes/pricing.jsx"),
  route("about", "./routes/about.jsx"),
  route("showcase", "./routes/showcase.jsx"),
  route("customers/:slug", "./routes/customer-story.jsx"),
  route("stream-test", "./routes/stream-test.jsx"),
  route("contact", "./routes/contact.jsx"),
  route("network", "./routes/network.jsx"),
  route("status", "./routes/status.jsx"),
  route("privacy", "./routes/privacy.jsx"),
  route("terms", "./routes/terms.jsx"),
  route("aup", "./routes/aup.jsx"),
  route("abuse", "./routes/abuse.jsx"),
  route("security", "./routes/security.jsx"),
  route("sitemap.xml", "./routes/sitemap.xml.js"),
  route("*", "./routes/not-found.jsx"),
];
