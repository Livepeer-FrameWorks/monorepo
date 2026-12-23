import { motion } from "framer-motion";
import { useState, useEffect, useRef, useSyncExternalStore } from "react";
import { useLocation } from "react-router";
import { CONTACT_TOPICS, contactTopic } from "@/lib/contactTopics";
import { signupUrl } from "@/lib/siteLinks";
import { Turnstile } from "@marsidev/react-turnstile";
import config from "../../config";
import { DISCORD_GUILD_ID } from "@frameworks/site-config";
import {
  EnvelopeIcon,
  ChatBubbleLeftRightIcon,
  ChatBubbleOvalLeftEllipsisIcon,
  BugAntIcon,
  UserIcon,
  CheckCircleIcon,
  ExclamationCircleIcon,
  ArrowTopRightOnSquareIcon,
} from "@heroicons/react/24/outline";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import { Alert, AlertTitle, AlertDescription } from "@/components/ui/alert";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion";
import { Section, SectionContainer } from "@/components/ui/section";
import { cn } from "@/lib/utils";
import {
  MarketingHero,
  MarketingBand,
  MarketingSlab,
  MarketingSlabHeader,
  MarketingGridSplit,
  MarketingStackedSeam,
  HeadlineStack,
  MarketingCTAButton,
  MarketingFinalCTA,
  MarketingScrollProgress,
  SectionDivider,
} from "@/components/marketing";

const subscribeNever = () => () => {};

const Contact = () => {
  const isTurnstileEnabled = Boolean(config.turnstileSiteKey);
  const defaultHumanCheck = isTurnstileEnabled ? "human" : "robot";

  // The page is prerendered without a query string, so ?topic= is read only
  // after hydration; until then the default topic renders on both sides.
  const location = useLocation();
  const isClient = useSyncExternalStore(
    subscribeNever,
    () => true,
    () => false
  );
  const search = isClient ? location.search : "";
  const urlTopic = contactTopic(new URLSearchParams(search).get("topic"));
  // A topic picked in the form sets the submitted value until the URL names
  // another one; the hero follows the URL topic only.
  const [topicChoice, setTopicChoice] = useState(null);
  const topic =
    topicChoice && topicChoice.search === search ? contactTopic(topicChoice.id) : urlTopic;

  const [formData, setFormData] = useState({
    name: "",
    email: "",
    company: "",
    message: "",
    phone_number: "",
    human_check: defaultHumanCheck,
  });

  const [loading, setLoading] = useState(false);
  const [success, setSuccess] = useState(false);
  const [error, setError] = useState("");
  const [turnstileToken, setTurnstileToken] = useState("");

  const [behavior, setBehavior] = useState({
    mouse: false,
    typed: false,
    formShownAt: Date.now(),
    submittedAt: null,
  });

  const formRef = useRef(null);

  useEffect(() => {
    const handleMouseMove = () => {
      setBehavior((prev) => ({ ...prev, mouse: true }));
    };

    const handleKeyDown = () => {
      setBehavior((prev) => ({ ...prev, typed: true }));
    };

    document.addEventListener("mousemove", handleMouseMove, { once: true });
    document.addEventListener("keydown", handleKeyDown, { once: true });

    return () => {
      document.removeEventListener("mousemove", handleMouseMove);
      document.removeEventListener("keydown", handleKeyDown);
    };
  }, []);

  const handleChange = (e) => {
    setFormData({
      ...formData,
      [e.target.name]: e.target.value,
    });
  };

  const contactMethods = [
    {
      icon: EnvelopeIcon,
      tone: "accent",
      title: "Email",
      subtitle: config.contactEmail,
      description: "Projects, support, pricing, and partnership questions.",
      link: { label: config.contactEmail, href: `mailto:${config.contactEmail}`, external: true },
    },
    {
      icon: ChatBubbleLeftRightIcon,
      tone: "yellow",
      title: "Discord Community",
      subtitle: "discord.gg/9J6haUjdAq",
      description: "Low-latency chat with the team and community.",
      link: { label: "discord.gg/9J6haUjdAq", href: config.discordUrl, external: true },
      widget: DISCORD_GUILD_ID
        ? `https://discord.com/widget?id=${DISCORD_GUILD_ID}&theme=dark`
        : null,
    },
    {
      icon: ChatBubbleOvalLeftEllipsisIcon,
      tone: "green",
      title: "Forum",
      subtitle: "forum.frameworks.network",
      description: "Structured discussions with the FrameWorks team.",
      link: { label: "forum.frameworks.network", href: config.forumUrl, external: true },
    },
    {
      icon: BugAntIcon,
      tone: "yellow",
      title: "GitHub Issues",
      subtitle: "Open an issue",
      description: "Report bugs or request new features.",
      link: { label: "Open an issue", href: `${config.githubUrl}/issues`, external: true },
    },
  ];

  const faqs = [
    {
      question: "What does sovereign mean in FrameWorks?",
      answer:
        "It means you can run the FrameWorks video and control-plane stack on your own infrastructure, our infrastructure, or both without video-cloud vendor lock-in. Storage and DNS are external integrations today; native storage and DNS are on the roadmap.",
    },
    {
      question: "How do I get started with FrameWorks?",
      answer:
        "Sign up for the hosted platform and stream on the Free plan, with no card needed. You can attach your own edge nodes later, or run the whole stack yourself with the frameworks CLI.",
    },
    {
      question: "Who answers support requests?",
      answer:
        "The video engineers who build FrameWorks and MistServer, during business hours on every plan. Enterprise agreements add custom terms such as SLAs, on-call support, custom development, and co-managed deployments.",
    },
    {
      question: "Can I get trial usage or custom pricing?",
      answer:
        "Yes. Choose trial usage or custom pricing in the form above and tell us about the workload. We set trial usage and custom terms up on your account.",
    },
    {
      question: "Can I run FrameWorks entirely on my own infrastructure?",
      answer:
        "Yes for the video platform and control plane: analytics (ClickHouse), event streaming (Kafka), edge nodes (MistServer), and mesh networking (WireGuard) can run on your servers. Current production deployments still need S3-compatible storage and managed DNS integrations while native Ceph-backed storage and self-hosted/Anycast DNS mature.",
    },
    {
      question: "Can I contribute to FrameWorks?",
      answer:
        "Absolutely. FrameWorks is public domain - use, modify, or distribute it without restrictions. Contributions are welcome via GitHub, Discord, or the forum.",
    },
    {
      question: "How do AI agents access FrameWorks?",
      answer:
        "Agents authenticate via wallet signature or API token, then use the MCP server or GraphQL API. Usage is charged to your account balance automatically.",
    },
    {
      question: "What is pay-as-you-go billing?",
      answer:
        "Add funds to your account via card or crypto. Delivered minutes and storage are deducted automatically; ingest, transcoding, and bandwidth are included. No invoices or monthly commitment. Top up again when your balance runs low.",
    },
    {
      question: "Can I use FrameWorks without an email account?",
      answer:
        "Yes. Connect an Ethereum wallet to authenticate. Your wallet address is your identity. You can optionally add an email later for notifications.",
    },
  ];

  const handleSubmit = async (e) => {
    e.preventDefault();
    setLoading(true);
    setError("");

    try {
      if (isTurnstileEnabled && !turnstileToken) {
        setError("Please complete the verification challenge before submitting.");
        setLoading(false);
        return;
      }

      const submissionData = {
        ...formData,
        topic: topic.id,
        behavior: {
          ...behavior,
          submittedAt: Date.now(),
        },
        turnstileToken: isTurnstileEnabled ? turnstileToken : undefined,
      };

      const apiUrl = `${config.contactApiUrl}/api/contact`;

      const response = await fetch(apiUrl, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
        },
        body: JSON.stringify(submissionData),
      });

      const result = await response.json();

      if (result.success) {
        setSuccess(true);
        setFormData({
          name: "",
          email: "",
          company: "",
          message: "",
          phone_number: "",
          human_check: defaultHumanCheck,
        });
        setBehavior({
          mouse: false,
          typed: false,
          formShownAt: Date.now(),
          submittedAt: null,
        });
        if (isTurnstileEnabled) {
          setTurnstileToken("");
        }
      } else {
        setError(result.error || "Failed to send message.");
        if (result.details && process.env.NODE_ENV === "development") {
          console.log("Validation errors:", result.details);
        }
        if (isTurnstileEnabled) {
          setTurnstileToken("");
        }
      }
    } catch (err) {
      setError("Network error. Please try again.");
      console.error("Contact form error:", err);
      if (isTurnstileEnabled) {
        setTurnstileToken("");
      }
    } finally {
      setLoading(false);
    }
  };

  const contactHeroAccents = [
    {
      kind: "beam",
      x: 14,
      y: 28,
      width: "clamp(28rem, 42vw, 36rem)",
      height: "clamp(18rem, 30vw, 26rem)",
      rotate: -18,
      fill: "linear-gradient(140deg, rgba(125, 207, 255, 0.28), rgba(16, 22, 38, 0.2))",
      opacity: 0.52,
      radius: "48px",
    },
    {
      kind: "spot",
      x: 66,
      y: 18,
      width: "clamp(24rem, 36vw, 30rem)",
      height: "clamp(22rem, 38vw, 30rem)",
      fill: "radial-gradient(circle, rgba(88, 150, 255, 0.24) 0%, transparent 68%)",
      opacity: 0.4,
      blur: "110px",
    },
    {
      kind: "beam",
      x: 78,
      y: 74,
      width: "clamp(20rem, 34vw, 28rem)",
      height: "clamp(18rem, 30vw, 24rem)",
      rotate: 18,
      fill: "linear-gradient(150deg, rgba(132, 196, 255, 0.22), rgba(18, 24, 42, 0.22))",
      opacity: 0.36,
      radius: "44px",
    },
  ];

  return (
    <div className="pt-16">
      <MarketingHero
        seed="/contact"
        eyebrow="Contact"
        title={urlTopic.title}
        description={urlTopic.description}
        align="left"
        surface="gradient"
        support="Email • Discord • Forum • Enterprise requests"
        accents={contactHeroAccents}
      />

      <SectionDivider />

      <Section className="bg-brand-surface">
        <SectionContainer>
          <MarketingBand surface="none">
            <HeadlineStack
              eyebrow="Get in touch"
              title="Choose how to reach us"
              subtitle="Pick a channel for real-time chat, or send us a message directly."
              align="left"
              underlineAlign="start"
            />
            <MarketingGridSplit align="start" stackAt="md" gap="lg">
              <motion.div
                className="w-full"
                initial={{ opacity: 0, x: -26 }}
                whileInView={{ opacity: 1, x: 0 }}
                viewport={{ once: true }}
                transition={{ duration: 0.55 }}
              >
                <MarketingStackedSeam
                  items={contactMethods}
                  className="contact-channels"
                  renderItem={(method, index) => {
                    const Icon = method.icon;
                    const slab = (
                      <div className="contact-method-slab" data-tone={method.tone}>
                        <div className="contact-method-slab__icon">
                          <Icon className="contact-method-slab__icon-symbol" aria-hidden="true" />
                        </div>
                        <div className="contact-method-slab__body">
                          <span className="contact-method-slab__title">{method.title}</span>
                          <span className="contact-method-slab__subtitle">
                            {method.subtitle ?? method.link?.label}
                          </span>
                          <p className="contact-method-slab__description">{method.description}</p>
                        </div>
                        <ArrowTopRightOnSquareIcon
                          className="contact-method-chevron"
                          aria-hidden="true"
                        />
                      </div>
                    );

                    if (method.link?.href) {
                      return (
                        <div key={method.title ?? index}>
                          <a
                            href={method.link.href}
                            target={method.link.external ? "_blank" : undefined}
                            rel={method.link.external ? "noreferrer noopener" : undefined}
                            className="contact-method-link"
                          >
                            {slab}
                          </a>
                          {method.widget && (
                            <iframe
                              src={method.widget}
                              width="100%"
                              height="300"
                              allowTransparency="true"
                              frameBorder="0"
                              sandbox="allow-popups allow-popups-to-escape-sandbox allow-same-origin allow-scripts"
                              className="mt-2 rounded-lg"
                              title="Discord widget"
                            />
                          )}
                        </div>
                      );
                    }

                    return slab;
                  }}
                />
              </motion.div>

              <motion.div
                className="w-full"
                initial={{ opacity: 0, x: 26 }}
                whileInView={{ opacity: 1, x: 0 }}
                viewport={{ once: true }}
                transition={{ duration: 0.55, delay: 0.1 }}
              >
                <div className="contact-form-panel">
                  <div className="contact-form-panel__header">
                    <h2 className="contact-form-panel__title">Send us a note</h2>
                    <p className="contact-form-panel__subtitle">
                      We usually reply within one business day.
                    </p>
                  </div>
                  <form ref={formRef} onSubmit={handleSubmit} className="contact-form space-y-6">
                    {isClient && !isTurnstileEnabled && (
                      <input
                        type="text"
                        name="phone_number"
                        value={formData.phone_number}
                        onChange={handleChange}
                        style={{ display: "none" }}
                        tabIndex="-1"
                        autoComplete="off"
                      />
                    )}

                    <div className="grid gap-6 md:grid-cols-2">
                      <div className="space-y-2">
                        <Label htmlFor="name">Name *</Label>
                        <Input
                          type="text"
                          id="name"
                          name="name"
                          value={formData.name}
                          onChange={handleChange}
                          required
                          disabled={success}
                          placeholder="Your name"
                        />
                      </div>
                      <div className="space-y-2">
                        <Label htmlFor="email">Email *</Label>
                        <Input
                          type="email"
                          id="email"
                          name="email"
                          value={formData.email}
                          onChange={handleChange}
                          required
                          disabled={success}
                          placeholder="you@example.com"
                        />
                      </div>
                    </div>

                    <div className="space-y-2">
                      <Label htmlFor="company">Company</Label>
                      <Input
                        type="text"
                        id="company"
                        name="company"
                        value={formData.company}
                        onChange={handleChange}
                        disabled={success}
                        placeholder="Your company"
                      />
                    </div>

                    <div className="space-y-2">
                      <Label htmlFor="topic">What is this about?</Label>
                      <select
                        id="topic"
                        name="topic"
                        value={topic.id}
                        onChange={(e) => setTopicChoice({ id: e.target.value, search })}
                        disabled={success}
                        className="contact-select flex h-9 w-full rounded-md border border-input bg-transparent px-3 py-1 text-base shadow-sm transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50 md:text-sm"
                      >
                        {CONTACT_TOPICS.map((option) => (
                          <option key={option.id} value={option.id}>
                            {option.label}
                          </option>
                        ))}
                      </select>
                    </div>

                    <div className="space-y-2">
                      <Label htmlFor="message">Message *</Label>
                      <Textarea
                        id="message"
                        name="message"
                        value={formData.message}
                        onChange={handleChange}
                        required
                        disabled={success}
                        placeholder="Tell us about your project or questions..."
                        rows={6}
                      />
                    </div>

                    {isClient && isTurnstileEnabled && !success ? (
                      <div className="contact-turnstile">
                        <span className="contact-turnstile__label">Security Check *</span>
                        <div className="contact-turnstile__widget">
                          <Turnstile
                            siteKey={config.turnstileSiteKey}
                            onSuccess={(token) => {
                              setTurnstileToken(token);
                              setFormData((prev) => ({ ...prev, human_check: "human" }));
                              setError("");
                            }}
                            onExpire={() => {
                              setTurnstileToken("");
                              setFormData((prev) => ({ ...prev, human_check: defaultHumanCheck }));
                            }}
                            onError={(err) => {
                              console.error("Turnstile error:", err);
                              setTurnstileToken("");
                              setFormData((prev) => ({ ...prev, human_check: defaultHumanCheck }));
                              setError(
                                "There was a problem with the verification challenge. Please try again."
                              );
                            }}
                            options={{ action: "contact_form", theme: "dark" }}
                          />
                        </div>
                      </div>
                    ) : null}

                    {isClient && !isTurnstileEnabled && (
                      <div className="contact-verification">
                        <label
                          className={cn(
                            "contact-verification__option contact-verification__option--human",
                            success && "is-disabled"
                          )}
                        >
                          <input
                            type="checkbox"
                            name="human_check"
                            checked={formData.human_check === "human"}
                            onChange={(e) =>
                              setFormData((prev) => ({
                                ...prev,
                                human_check: e.target.checked ? "human" : "robot",
                              }))
                            }
                            disabled={success}
                            className="contact-verification__radio"
                          />
                          <UserIcon className="contact-verification__icon" />
                          <span className="contact-verification__copy">
                            I confirm I am not a robot
                          </span>
                        </label>
                      </div>
                    )}

                    {success ? (
                      <motion.div initial={{ opacity: 0, y: 20 }} animate={{ opacity: 1, y: 0 }}>
                        <Alert className="contact-alert contact-alert--success">
                          <CheckCircleIcon className="h-5 w-5" />
                          <AlertTitle>Message sent successfully</AlertTitle>
                          <AlertDescription>
                            Thank you for reaching out. We will respond shortly.
                          </AlertDescription>
                        </Alert>
                      </motion.div>
                    ) : (
                      <MarketingCTAButton
                        intent="primary"
                        type="submit"
                        disabled={!isClient || loading || (isTurnstileEnabled && !turnstileToken)}
                        className="w-full justify-center"
                      >
                        {loading ? (
                          <span className="flex items-center justify-center gap-2">
                            <span className="h-4 w-4 animate-spin rounded-full border-2 border-current border-t-transparent" />
                            Sending...
                          </span>
                        ) : (
                          "Send Message"
                        )}
                      </MarketingCTAButton>
                    )}

                    {error && (
                      <motion.div initial={{ opacity: 0, y: 20 }} animate={{ opacity: 1, y: 0 }}>
                        <Alert className="contact-alert contact-alert--error">
                          <ExclamationCircleIcon className="h-5 w-5" />
                          <AlertTitle>Error</AlertTitle>
                          <AlertDescription>{error}</AlertDescription>
                        </Alert>
                      </motion.div>
                    )}
                  </form>
                </div>
              </motion.div>
            </MarketingGridSplit>
          </MarketingBand>
        </SectionContainer>
      </Section>

      <SectionDivider />

      <Section className="bg-brand-surface-muted">
        <SectionContainer>
          <motion.div
            initial={{ opacity: 0, y: 30 }}
            whileInView={{ opacity: 1, y: 0 }}
            viewport={{ once: true }}
            transition={{ duration: 0.6 }}
          >
            <MarketingSlab variant="feature-panel">
              <MarketingSlabHeader
                as="h2"
                eyebrow="FAQ"
                title="Common questions"
                subtitle="Quick answers to the questions we hear most often."
              />
              <Accordion type="single" collapsible className="marketing-accordion">
                {faqs.map((faq, index) => (
                  <AccordionItem key={faq.question} value={`faq-${index}`}>
                    <AccordionTrigger>{faq.question}</AccordionTrigger>
                    <AccordionContent>
                      <div className="marketing-accordion__answer">
                        <p>{faq.answer}</p>
                      </div>
                    </AccordionContent>
                  </AccordionItem>
                ))}
              </Accordion>
            </MarketingSlab>
          </motion.div>
        </SectionContainer>
      </Section>

      <SectionDivider />

      <Section className="px-0">
        <MarketingFinalCTA
          variant="band"
          eyebrow="Next steps"
          title="Partner with FrameWorks"
          description="Tell us what you are building. We usually reply within one business day."
          primaryAction={{
            label: "Start Free",
            href: signupUrl(config.appUrl, "contact-final"),
            external: true,
          }}
          secondaryAction={[
            {
              label: "Browse Docs",
              href: config.docsUrl,
              external: true,
            },
            {
              label: "See the showcase",
              to: "/showcase",
            },
          ]}
        />
      </Section>

      <MarketingScrollProgress />
    </div>
  );
};

export default Contact;
